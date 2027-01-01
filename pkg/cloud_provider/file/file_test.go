package file

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	filev1beta1 "google.golang.org/api/file/v1beta1"
	"google.golang.org/api/option"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

func TestCompareInstances(t *testing.T) {
	cases := []struct {
		name               string
		a                  *ServiceInstance
		b                  *ServiceInstance
		expectedMismatches []string
	}{
		{
			name: "matches equal",
			a: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
			b: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
		},
		{
			name: "matches equal rounded capacity",
			a: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
			b: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10*util.Gb - 1,
				},
				Network: Network{
					Name: "networkName",
				},
			},
		},
		{
			name: "matches equal tier lowercase",
			a: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
			b: &ServiceInstance{
				Tier: "TIER",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
		},
		{
			name: "nothing matches",
			a: &ServiceInstance{
				Tier: "tier",
				Volume: Volume{
					Name:      "volName",
					SizeBytes: 10 * util.Gb,
				},
				Network: Network{
					Name: "networkName",
				},
			},
			b: &ServiceInstance{
				Tier: "tier2",
				Volume: Volume{
					Name:      "volName2",
					SizeBytes: 10*util.Gb + 1,
				},
				Network: Network{
					Name: "networkName2",
				},
			},
			expectedMismatches: []string{
				"tier",
				"volume name",
				"volume size",
				"network name",
			},
		},
	}

	for _, test := range cases {
		err := CompareInstances(test.a, test.b)
		if len(test.expectedMismatches) == 0 {
			if err != nil {
				t.Errorf("test %v failed: expected match, got %v", test.name, err)
			}
		} else {
			if err == nil {
				t.Errorf("test %v failed: expected mismatches, got success", test.name)
			} else {
				for _, mismatch := range test.expectedMismatches {
					if !strings.Contains(err.Error(), mismatch) {
						t.Errorf("test %v failed: didn't get expected mismatch %v", test.name, mismatch)
					}
				}
			}
		}
	}
}

func TestUpdateInstancePerformance(t *testing.T) {
	ctx := context.Background()
	mgr := &gcfsServiceManager{}

	// nil perfConfig -> error
	if err := mgr.UpdateInstancePerformance(ctx, &ServiceInstance{}, nil); err == nil {
		t.Fatalf("expected error for nil perfConfig")
	}

	// zero values -> error
	if err := mgr.UpdateInstancePerformance(ctx, &ServiceInstance{}, &PerformanceConfig{}); err == nil {
		t.Fatalf("expected error for empty perfConfig")
	}

	// success path using httptest server to mock PATCH and operations GET
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// return an operation for PATCH and return done=true for GET on operations
		if r.Method == "PATCH" && strings.Contains(r.URL.Path, "/instances/") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":false}`)
			return
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/operations/") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":true}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	// create file service pointing to test server
	svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
	if err != nil {
		t.Fatalf("failed to create file service: %v", err)
	}

	mgr.instancesService = filev1beta1.NewProjectsLocationsInstancesService(svc)
	mgr.operationsService = filev1beta1.NewProjectsLocationsOperationsService(svc)

	si := &ServiceInstance{Project: "proj", Location: "loc", Name: "name"}
	perf := &PerformanceConfig{FixedIOPS: 100}

	if err := mgr.UpdateInstancePerformance(ctx, si, perf); err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
}

func TestCreateInstance_PerformanceConfig(t *testing.T) {
	ctx := context.Background()
	mgr := &gcfsServiceManager{}

	// Mock server to capture Create request and return operation and instance
	var captured filev1beta1.Instance
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.Contains(r.URL.Path, "/instances") {
			if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":false}`)
			return
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/operations/") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":true}`)
			return
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/instances/") {
			// return the instance including performance config (only FixedIops)
			inst := filev1beta1.Instance{
				Name:       "projects/proj/locations/loc/instances/name",
				Tier:       "tier",
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol", CapacityGb: 10}},
				Networks:   []*filev1beta1.NetworkConfig{{Network: "net"}},
				PerformanceConfig: &filev1beta1.PerformanceConfig{
					FixedIops: &filev1beta1.FixedIOPS{MaxIops: 42},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&inst)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
	if err != nil {
		t.Fatalf("failed to create file service: %v", err)
	}

	mgr.instancesService = filev1beta1.NewProjectsLocationsInstancesService(svc)
	mgr.operationsService = filev1beta1.NewProjectsLocationsOperationsService(svc)

	si := &ServiceInstance{Project: "proj", Location: "loc", Name: "name", PerformanceConfig: &PerformanceConfig{FixedIOPS: 1000}, Volume: Volume{Name: "vol"}, Network: Network{Name: "net"}}

	_, err = mgr.CreateInstance(ctx, si)
	if err != nil {
		t.Fatalf("CreateInstance failed: %v", err)
	}

	if captured.PerformanceConfig == nil {
		t.Fatalf("expected PerformanceConfig to be sent in Create request")
	}
	if captured.PerformanceConfig.FixedIops == nil || captured.PerformanceConfig.FixedIops.MaxIops != 1000 {
		t.Fatalf("unexpected FixedIops in request: %+v", captured.PerformanceConfig.FixedIops)
	}
	if captured.PerformanceConfig.IopsPerTb != nil {
		t.Fatalf("did not expect IopsPerTb in request: %+v", captured.PerformanceConfig.IopsPerTb)
	}

	siBoth := &ServiceInstance{Project: "proj", Location: "loc", Name: "name", PerformanceConfig: &PerformanceConfig{FixedIOPS: 1, IOPSPerTB: 2}, Volume: Volume{Name: "vol"}, Network: Network{Name: "net"}}
	_, err = mgr.CreateInstance(ctx, siBoth)
	if err == nil {
		t.Fatalf("expected CreateInstance to fail when both performance params set")
	}
}

func TestResizeInstancePreservesNfsExportOptions(t *testing.T) {
	const (
		instancePathSuffix = "/projects/proj/locations/loc/instances/inst1"
		opPathSuffix       = "/projects/proj/locations/loc/operations/op1"
	)

	ctx := context.Background()
	wantRules := []*filev1beta1.NfsExportOptions{
		{
			AccessMode: "READ_WRITE",
			IpRanges:   []string{"10.10.0.4/32"},
			SquashMode: "ROOT_SQUASH",
			AnonUid:    1000,
			AnonGid:    2000,
			Network:    "projects/proj/global/networks/custom-vpc",
		},
		{
			AccessMode:      "READ_ONLY",
			IpRanges:        []string{"10.20.0.0/24"},
			SquashMode:      "NO_ROOT_SQUASH",
			SecurityFlavors: []string{"KRB5P"},
			Network:         "projects/proj/global/networks/custom-vpc",
		},
	}

	tests := []struct {
		name                  string
		getHTTPStatus         int
		cancelCtx             bool
		expiredDeadline       bool
		closeServerBeforeCall bool
		// rawGetBody, if set, returns the literal GET instance body for the
		// current capacity and overrides getInstance.
		rawGetBody         func(capacityGb int64) string
		opResponse         string
		getInstance        *filev1beta1.Instance
		wantErrCode        codes.Code
		wantErrSubstr      string
		wantPatchCalled    bool
		wantPatchedOptions []*filev1beta1.NfsExportOptions
		// wantCallSequence is every request that reaches the server on rows that
		// must not send a PATCH, nil if the client fails before sending any.
		wantCallSequence []string
	}{
		{
			name:          "preserves existing export options verbatim",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:             "vol1",
						CapacityGb:       1024,
						NfsExportOptions: wantRules,
						SourceBackup:     "projects/proj/locations/loc/backups/bk1",
					},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantPatchCalled:    true,
			wantPatchedOptions: wantRules,
		},
		{
			name:          "no export options stays empty",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:       "vol1",
						CapacityGb: 1024,
					},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantPatchCalled:    true,
			wantPatchedOptions: nil,
		},
		{
			name:          "empty non-nil export options stays omitted",
			getHTTPStatus: http.StatusOK,
			rawGetBody: func(capacityGb int64) string {
				return fmt.Sprintf(`{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[{"name":"vol1","capacityGb":"%d","nfsExportOptions":[]}],"networks":[{"network":"custom-vpc"}]}`, capacityGb)
			},
			wantPatchCalled:    true,
			wantPatchedOptions: nil,
		},
		{
			name:             "GET 404 returns NotFound without sending PATCH",
			getHTTPStatus:    http.StatusNotFound,
			wantErrCode:      codes.NotFound,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:             "GET 403 returns PermissionDenied without sending PATCH",
			getHTTPStatus:    http.StatusForbidden,
			wantErrCode:      codes.PermissionDenied,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:             "GET 400 returns InvalidArgument without sending PATCH",
			getHTTPStatus:    http.StatusBadRequest,
			wantErrCode:      codes.InvalidArgument,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:             "GET 429 returns ResourceExhausted without sending PATCH",
			getHTTPStatus:    http.StatusTooManyRequests,
			wantErrCode:      codes.ResourceExhausted,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:             "GET canceled context returns Canceled without sending PATCH",
			getHTTPStatus:    http.StatusOK,
			cancelCtx:        true,
			wantErrCode:      codes.Canceled,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: nil,
		},
		{
			name:             "GET deadline exceeded returns DeadlineExceeded without sending PATCH",
			getHTTPStatus:    http.StatusOK,
			expiredDeadline:  true,
			wantErrCode:      codes.DeadlineExceeded,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: nil,
		},
		{
			name:             "GET 500 returns Unavailable without sending PATCH",
			getHTTPStatus:    http.StatusInternalServerError,
			wantErrCode:      codes.Unavailable,
			wantErrSubstr:    "before resize",
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:                  "GET transport error returns Unavailable without sending PATCH",
			getHTTPStatus:         http.StatusOK,
			closeServerBeforeCall: true,
			wantErrCode:           codes.Unavailable,
			wantErrSubstr:         "before resize",
			wantPatchCalled:       false,
			wantCallSequence:      nil,
		},
		{
			name:          "share name mismatch returns FailedPrecondition without sending PATCH",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:             "other_share",
						CapacityGb:       1024,
						NfsExportOptions: wantRules,
					},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantErrCode:      codes.FailedPrecondition,
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:          "empty FileShares returns FailedPrecondition without sending PATCH",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name:     "projects/proj/locations/loc/instances/inst1",
				Tier:     "STANDARD",
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantErrCode:      codes.FailedPrecondition,
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:          "multiple FileShares returns FailedPrecondition without sending PATCH",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:             "vol1",
						CapacityGb:       1024,
						NfsExportOptions: wantRules,
					},
					{
						Name:       "vol2",
						CapacityGb: 1024,
					},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantErrCode:      codes.FailedPrecondition,
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:          "nil FileShares entry returns FailedPrecondition without sending PATCH",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name:       "projects/proj/locations/loc/instances/inst1",
				Tier:       "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{nil},
				Networks:   []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantErrCode:      codes.FailedPrecondition,
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:             "null JSON GET response returns FailedPrecondition without sending PATCH",
			getHTTPStatus:    http.StatusOK,
			rawGetBody:       func(int64) string { return "null" },
			wantErrCode:      codes.FailedPrecondition,
			wantPatchCalled:  false,
			wantCallSequence: []string{"GET instance"},
		},
		{
			name:          "failing resize operation returns error after PATCH without post-resize GET",
			getHTTPStatus: http.StatusOK,
			getInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:             "vol1",
						CapacityGb:       1024,
						NfsExportOptions: wantRules,
						SourceBackup:     "projects/proj/locations/loc/backups/bk1",
					},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			opResponse:         `{"name":"projects/proj/locations/loc/operations/op1","done":true,"error":{"code":13,"message":"mock resize failure"}}`,
			wantErrCode:        codes.Internal,
			wantErrSubstr:      "mock resize failure",
			wantPatchCalled:    true,
			wantPatchedOptions: wantRules,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var calls []string
			var capturedMask string
			var capturedPatch filev1beta1.Instance
			var capturedRawPatch map[string]any
			var currentCapacity int64 = 1024

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, opPathSuffix):
					mu.Lock()
					calls = append(calls, "GET operation")
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if tc.opResponse != "" {
						_, _ = io.WriteString(w, tc.opResponse)
						return
					}
					fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":true}`)
					return
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, instancePathSuffix):
					mu.Lock()
					calls = append(calls, "GET instance")
					capGb := currentCapacity
					mu.Unlock()
					if tc.getHTTPStatus != http.StatusOK {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.getHTTPStatus)
						fmt.Fprintf(w, `{"error":{"code":%d,"message":"mock error"}}`, tc.getHTTPStatus)
						return
					}
					if tc.rawGetBody != nil {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, tc.rawGetBody(capGb))
						return
					}
					if tc.getInstance == nil {
						http.Error(w, "nil mock instance", http.StatusInternalServerError)
						return
					}
					resp := *tc.getInstance
					if len(tc.getInstance.FileShares) > 0 {
						resp.FileShares = make([]*filev1beta1.FileShareConfig, len(tc.getInstance.FileShares))
						for i, fs := range tc.getInstance.FileShares {
							if fs == nil {
								continue
							}
							shareCopy := *fs
							if i == 0 {
								shareCopy.CapacityGb = capGb
							}
							resp.FileShares[i] = &shareCopy
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(&resp)
					return
				case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, instancePathSuffix):
					mu.Lock()
					calls = append(calls, "PATCH instance")
					mu.Unlock()
					rawBody, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					var decoded filev1beta1.Instance
					if err := json.Unmarshal(rawBody, &decoded); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					var rawMap map[string]any
					if err := json.Unmarshal(rawBody, &rawMap); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					mu.Lock()
					capturedMask = r.URL.Query().Get("updateMask")
					capturedPatch = decoded
					capturedRawPatch = rawMap
					if len(decoded.FileShares) > 0 && decoded.FileShares[0] != nil {
						currentCapacity = decoded.FileShares[0].CapacityGb
					}
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":false}`)
					return
				default:
					t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
			if err != nil {
				t.Fatalf("failed to create file service: %v", err)
			}
			mgr := &gcfsServiceManager{
				instancesService:  filev1beta1.NewProjectsLocationsInstancesService(svc),
				operationsService: filev1beta1.NewProjectsLocationsOperationsService(svc),
				opPoll:            PollOpts{Interval: time.Millisecond, Timeout: 5 * time.Second},
			}

			si := &ServiceInstance{
				Project:  "proj",
				Location: "loc",
				Name:     "inst1",
				Tier:     "STANDARD",
				Volume:   Volume{Name: "vol1", SizeBytes: 2048 * util.Gb},
				Network:  Network{Name: "custom-vpc"},
			}

			callCtx := ctx
			if tc.cancelCtx {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithCancel(ctx)
				cancel()
				defer cancel()
			} else if tc.expiredDeadline {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			if tc.closeServerBeforeCall {
				ts.Close()
			}

			got, err := mgr.ResizeInstance(callCtx, si)
			ts.Close()

			mu.Lock()
			gotCalls := calls
			gotMask := capturedMask
			gotPatch := capturedPatch
			gotRawPatch := capturedRawPatch
			mu.Unlock()

			if !tc.wantPatchCalled {
				if diff := cmp.Diff(tc.wantCallSequence, gotCalls); diff != "" {
					t.Fatalf("HTTP call sequence mismatch (-want +got):\n%s", diff)
				}
			} else {
				// Only the GET and the single PATCH matter here. How often the
				// operation is polled is up to waitForOp.
				if len(gotCalls) < 2 || gotCalls[0] != "GET instance" || gotCalls[1] != "PATCH instance" {
					t.Fatalf("calls = %q, want GET instance and then PATCH instance first (err=%v)", gotCalls, err)
				}
				if slices.Contains(gotCalls[2:], "PATCH instance") {
					t.Fatalf("calls = %q, want exactly one PATCH instance (err=%v)", gotCalls, err)
				}
				if tc.wantErrCode != codes.OK && slices.Contains(gotCalls[2:], "GET instance") {
					t.Errorf("calls = %q, want no GET instance after a failed resize", gotCalls)
				}
				if gotMask != "file_shares" {
					t.Errorf("updateMask = %q, want %q", gotMask, "file_shares")
				}
				if len(gotPatch.FileShares) != 1 {
					t.Fatalf("patched FileShares len = %d, want 1 (err=%v)", len(gotPatch.FileShares), err)
				}
				if gotPatch.FileShares[0].Name != "vol1" {
					t.Errorf("patched FileShares[0].Name = %q, want %q", gotPatch.FileShares[0].Name, "vol1")
				}
				if gotPatch.FileShares[0].CapacityGb != 2048 {
					t.Errorf("patched CapacityGb = %d, want 2048", gotPatch.FileShares[0].CapacityGb)
				}
				if gotPatch.FileShares[0].SourceBackup != "" {
					t.Errorf("patched SourceBackup = %q, want empty", gotPatch.FileShares[0].SourceBackup)
				}
				rawShares, ok := gotRawPatch["fileShares"].([]any)
				if !ok || len(rawShares) != 1 {
					t.Fatalf("raw PATCH fileShares = %#v, want 1-element array", gotRawPatch["fileShares"])
				}
				rawShare, ok := rawShares[0].(map[string]any)
				if !ok {
					t.Fatalf("raw PATCH fileShares[0] = %#v, want object", rawShares[0])
				}
				if _, hasSourceBackup := rawShare["sourceBackup"]; hasSourceBackup {
					t.Errorf("raw PATCH unexpectedly included sourceBackup key: %#v", rawShare["sourceBackup"])
				}
				if len(tc.wantPatchedOptions) == 0 {
					if _, hasExportOpts := rawShare["nfsExportOptions"]; hasExportOpts {
						t.Errorf("raw PATCH unexpectedly included nfsExportOptions key: %#v", rawShare["nfsExportOptions"])
					}
				}
				if diff := cmp.Diff(tc.wantPatchedOptions, gotPatch.FileShares[0].NfsExportOptions); diff != "" {
					t.Errorf("patched NfsExportOptions mismatch (-want +got):\n%s", diff)
				}
			}
			if tc.wantErrCode != codes.OK {
				if err == nil {
					t.Fatalf("expected error with code %v, got nil", tc.wantErrCode)
				}
				if got != nil {
					t.Errorf("expected nil instance on error, got %+v", got)
				}
				gotCode := status.Code(StatusError(err))
				if gotCode != tc.wantErrCode {
					t.Fatalf("StatusError code = %v, want %v (err=%v)", gotCode, tc.wantErrCode, err)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResizeInstance returned unexpected error: %v", err)
			}
			if got == nil || got.Volume.SizeBytes != 2048*util.Gb {
				t.Errorf("returned instance size = %+v, want %d", got, 2048*util.Gb)
			}
		})
	}
}

func TestDeleteBackupAPIError(t *testing.T) {
	backupID := "projects/proj/locations/loc/backups/backup-1"
	tests := []struct {
		name       string
		httpStatus int
		apiStatus  string
		wantCode   codes.Code
	}{
		{
			name:       "permission denied",
			httpStatus: http.StatusForbidden,
			apiStatus:  "PERMISSION_DENIED",
			wantCode:   codes.PermissionDenied,
		},
		{
			name:       "too many requests",
			httpStatus: http.StatusTooManyRequests,
			apiStatus:  "RESOURCE_EXHAUSTED",
			wantCode:   codes.ResourceExhausted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The API refuses the delete call, so no operation comes back.
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.URL.Path != "/v1beta1/"+backupID {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.httpStatus)
				fmt.Fprintf(w, `{"error":{"code":%d,"message":"delete refused","status":%q}}`, tc.httpStatus, tc.apiStatus)
			}))
			defer ts.Close()

			ctx := context.Background()
			svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
			if err != nil {
				t.Fatalf("failed to create file service: %v", err)
			}
			mgr := &gcfsServiceManager{backupService: filev1beta1.NewProjectsLocationsBackupsService(svc)}

			err = mgr.DeleteBackup(ctx, backupID)
			if err == nil {
				t.Fatalf("expected an error, got nil")
			}
			// DeleteSnapshot passes the error to StatusError, so the API error must stay wrapped.
			if got := status.Code(StatusError(err)); got != tc.wantCode {
				t.Errorf("expected code %v, got %v (error: %v)", tc.wantCode, got, err)
			}
		})
	}
}

func TestCloudInstanceToServiceInstance_PerformanceConfig(t *testing.T) {
	inst := &filev1beta1.Instance{
		Name:       fmt.Sprintf("projects/%s/locations/%s/instances/%s", "proj", "loc", "name"),
		Tier:       "tier",
		FileShares: []*filev1beta1.FileShareConfig{{Name: "vol", CapacityGb: 10}},
		Networks:   []*filev1beta1.NetworkConfig{{Network: "net", IpAddresses: []string{"1.2.3.4"}}},
		PerformanceConfig: &filev1beta1.PerformanceConfig{
			FixedIops: &filev1beta1.FixedIOPS{MaxIops: 1234},
			IopsPerTb: &filev1beta1.IOPSPerTB{MaxIopsPerTb: 5678},
		},
	}

	si, err := cloudInstanceToServiceInstance(inst)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if si.PerformanceConfig == nil {
		t.Fatalf("expected PerformanceConfig to be populated")
	}
	if si.PerformanceConfig.FixedIOPS != 1234 {
		t.Fatalf("expected FixedIOPS 1234, got %d", si.PerformanceConfig.FixedIOPS)
	}
	if si.PerformanceConfig.IOPSPerTB != 5678 {
		t.Fatalf("expected IOPSPerTB 5678, got %d", si.PerformanceConfig.IOPSPerTB)
	}
}

func TestGetInstanceNameFromURI(t *testing.T) {
	cases := []struct {
		name      string
		uri       string
		project   string
		location  string
		instance  string
		expectErr bool
	}{
		{
			name:     "good",
			uri:      "projects/test-project1/locations/test-$location/instances/test-^instance",
			project:  "test-project1",
			location: "test-$location",
			instance: "test-^instance",
		},
		{
			name:      "bad prefix",
			uri:       "badprojects/test-project/locations/test-location/instances/test-instance",
			expectErr: true,
		},
		{
			name:      "bad suffix",
			uri:       "projects/test-project/locations/test-location/instances/test-instance/bad",
			expectErr: true,
		},
		{
			name:      "missing instance",
			uri:       "projects/test-project/locations/test-location/instances/",
			expectErr: true,
		},
		{
			name:      "missing location",
			uri:       "projects/test-project/locations//instances/test-instance",
			expectErr: true,
		},
		{
			name:      "missing project",
			uri:       "projects//locations/test-location/instances/test-instance",
			expectErr: true,
		},
	}

	for _, test := range cases {
		project, location, instance, err := GetInstanceNameFromURI(test.uri)
		if err == nil && test.expectErr {
			t.Errorf("test %v failed: got success", test.name)
		}
		if err != nil && !test.expectErr {
			t.Errorf("test %v failed: got error: %v", test.name, err)
		}

		if project != test.project {
			t.Errorf("test %v failed: got project %q, expected %q", test.name, project, test.project)
		}
		if location != test.location {
			t.Errorf("test %v failed: got location %q, expected %q", test.name, location, test.location)
		}
		if instance != test.instance {
			t.Errorf("test %v failed: got instance %q, expected %q", test.name, instance, test.instance)
		}
	}
}

func TestIsMultishareInstanceTarget(t *testing.T) {
	tests := []struct {
		name     string
		inputuri string
		match    bool
	}{
		{
			name:     "empty",
			inputuri: "",
		},
		{
			name:     "invalid case 1",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance/shares/test-share",
		},
		{
			name:     "invalid case 2",
			inputuri: "projectstest-project/locations/us-central1/instances/test-instance/shares/test-share",
		},
		{
			name:     "invalid case 3",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance/",
		},
		{
			name:     "valid case 1",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance",
			match:    true,
		},
		{
			name:     "valid case 2",
			inputuri: "projects/test-project/locations/us-central1-c/instances/test-instance",
			match:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if IsInstanceTarget(tc.inputuri) != tc.match {
				t.Errorf("unecpected error")
			}
		})
	}
}

func TestIsMultishareShareTarget(t *testing.T) {
	tests := []struct {
		name     string
		inputuri string
		match    bool
	}{
		{
			name:     "empty",
			inputuri: "",
		},
		{
			name:     "invalid case 1",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance",
		},
		{
			name:     "invalid case 2",
			inputuri: "projectstest-project/locations/us-central1/instances/test-instance",
		},
		{
			name:     "invalid case 3",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance/shares/test-share/",
		},
		{
			name:     "valid case 1",
			inputuri: "projects/test-project/locations/us-central1/instances/test-instance/shares/test-share",
			match:    true,
		},
		{
			name:     "valid case 2",
			inputuri: "projects/test-project/locations/us-central1-c/instances/test-instance/shares/test-share",
			match:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if IsShareTarget(tc.inputuri) != tc.match {
				t.Errorf("unecpected error")
			}
		})
	}
}

func TestGenerateMultishareInstanceURI(t *testing.T) {
	tests := []struct {
		name          string
		input         *MultishareInstance
		expectedUri   string
		errorExpected bool
	}{
		{
			name:          "nil instance",
			errorExpected: true,
		},
		{
			name: "empty project",
			input: &MultishareInstance{
				Location: "us-central1",
				Name:     "test",
			},
			errorExpected: true,
		},
		{
			name: "empty location",
			input: &MultishareInstance{
				Project: "test-project",
				Name:    "test",
			},
			errorExpected: true,
		},
		{
			name: "empty name",
			input: &MultishareInstance{
				Location: "us-central1",
				Project:  "test-project",
			},
			errorExpected: true,
		},
		{
			name: "valid input",
			input: &MultishareInstance{
				Location: "us-central1",
				Project:  "test-project",
				Name:     "test-instance",
			},
			expectedUri: "projects/test-project/locations/us-central1/instances/test-instance",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uri, err := GenerateMultishareInstanceURI(tc.input)
			if err != nil && !tc.errorExpected {
				t.Errorf("unexpected error")
			}
			if err == nil && tc.errorExpected {
				t.Errorf("expected error got nil")
			}
			if tc.expectedUri != uri {
				t.Errorf("got %s, want %s", uri, tc.expectedUri)
			}
		})
	}
}

func TestGenerateShareURI(t *testing.T) {
	tests := []struct {
		name          string
		input         *Share
		expectedUri   string
		errorExpected bool
	}{
		{
			name:          "nil share",
			errorExpected: true,
		},
		{
			name:          "nil share parent",
			errorExpected: true,
			input: &Share{
				Name: "test-share",
			},
		},
		{
			name: "empty project",
			input: &Share{
				Parent: &MultishareInstance{
					Location: "us-central1",
				},
				Name: "test-share",
			},
			errorExpected: true,
		},
		{
			name: "empty location",
			input: &Share{
				Parent: &MultishareInstance{
					Project: "test-project",
				},
				Name: "test-share",
			},
			errorExpected: true,
		},
		{
			name: "empty instance name",
			input: &Share{
				Parent: &MultishareInstance{
					Project:  "test-project",
					Location: "us-central1",
				},
				Name: "test-share",
			},
			errorExpected: true,
		},
		{
			name: "valid input",
			input: &Share{
				Parent: &MultishareInstance{
					Location: "us-central1",
					Project:  "test-project",
					Name:     "test-instance",
				},
				Name: "test-share",
			},
			expectedUri: "projects/test-project/locations/us-central1/instances/test-instance/shares/test-share",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uri, err := GenerateShareURI(tc.input)
			if err != nil && !tc.errorExpected {
				t.Errorf("unexpected error")
			}
			if err == nil && tc.errorExpected {
				t.Errorf("expected error got nil")
			}
			if tc.expectedUri != uri {
				t.Errorf("got %s, want %s", uri, tc.expectedUri)
			}
		})
	}
}

func TestCreateFilestoreEndpointUrlBasePath(t *testing.T) {
	var (
		testBasePath    = "https://" + testEndpoint + "/"
		stagingBasePath = "https://" + stagingEndpoint + "/"
	)
	_ = testBasePath
	tests := []struct {
		name          string
		inputurl      string
		opurl         string
		errorExpected bool
	}{
		{
			name:  "tc1 - empty endpoint, prod base path picked",
			opurl: prodBasePath,
		},
		{
			name:     "tc1 - test endpoint",
			inputurl: testEndpoint,
			opurl:    testBasePath,
		},
		{
			name:     "tc2 - staging endpoint",
			inputurl: stagingEndpoint,
			opurl:    stagingBasePath,
		},
		{
			name:     "tc3 - prod endpoint",
			inputurl: prodEndpoint,
			opurl:    prodBasePath,
		},
		{
			name:          "tc4 - invalid endpoint",
			inputurl:      "Test-file.googleapis.com",
			errorExpected: true,
		},
		{
			name:          "tc5 - invalid endpoint",
			inputurl:      "random.com",
			errorExpected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			url, err := createFilestoreEndpointUrlBasePath(tc.inputurl)
			if err != nil && !tc.errorExpected {
				t.Errorf("unexpected error %v", err)
			}
			if err == nil && tc.errorExpected {
				t.Errorf("expected error got nil")
			}
			if tc.opurl != url {
				t.Errorf("got %s, want %s", url, tc.opurl)
			}
		})
	}
}

func TestIsContextError(t *testing.T) {
	cases := []struct {
		name            string
		err             error
		expectedErrCode *codes.Code
	}{
		{
			name:            "deadline exceeded error",
			err:             context.DeadlineExceeded,
			expectedErrCode: util.ErrCodePtr(codes.DeadlineExceeded),
		},
		{
			name:            "contains 'context deadline exceeded'",
			err:             fmt.Errorf("got error: %w", context.DeadlineExceeded),
			expectedErrCode: util.ErrCodePtr(codes.DeadlineExceeded),
		},
		{
			name:            "context canceled error",
			err:             context.Canceled,
			expectedErrCode: util.ErrCodePtr(codes.Canceled),
		},
		{
			name:            "contains 'context canceled'",
			err:             fmt.Errorf("got error: %w", context.Canceled),
			expectedErrCode: util.ErrCodePtr(codes.Canceled),
		},
		{
			name:            "does not contain 'context canceled' or 'context deadline exceeded'",
			err:             fmt.Errorf("unknown error"),
			expectedErrCode: nil,
		},
		{
			name:            "nil error",
			err:             nil,
			expectedErrCode: nil,
		},
	}

	for _, test := range cases {
		errCode := isContextError(test.err)
		if (test.expectedErrCode == nil) != (errCode == nil) {
			t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
		}
		if test.expectedErrCode != nil && *errCode != *test.expectedErrCode {
			t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
		}
	}
}

func TestCodeForError(t *testing.T) {
	getGoogleAPIWrappedError := func(err error) *googleapi.Error {
		apierr, _ := apierror.ParseError(err, false)
		wrappedError := &googleapi.Error{}
		wrappedError.Wrap(apierr)

		return wrappedError
	}
	getAPIError := func(err error) *apierror.APIError {
		apierror, _ := apierror.ParseError(err, true)
		return apierror
	}
	cases := []struct {
		name            string
		err             error
		expectedErrCode *codes.Code
	}{
		{
			name: "googleapi.Error that wraps apierror.APIError of http kind",
			err: getGoogleAPIWrappedError(&googleapi.Error{
				Code:    404,
				Message: "data requested not found error",
			}),
			expectedErrCode: util.ErrCodePtr(codes.NotFound),
		},
		{
			name: "googleapi.Error that wraps apierror.APIError of status kind",
			err: getGoogleAPIWrappedError(status.New(
				codes.Internal, "Internal status error",
			).Err()),
			expectedErrCode: util.ErrCodePtr(codes.Internal),
		},
		{
			name: "apierror.APIError of status kind",
			err: getAPIError(status.New(
				codes.Canceled, "Internal status error",
			).Err()),
			expectedErrCode: util.ErrCodePtr(codes.Canceled),
		},
		{
			name: "apierror.APIError of http kind",
			err: getAPIError(&googleapi.Error{
				Code:    404,
				Message: "data requested not found error",
			}),
			expectedErrCode: util.ErrCodePtr(codes.NotFound),
		},
		{
			name:            "apierror.APIError wrapped 429 http error",
			err:             fmt.Errorf("got error: %w", &googleapi.Error{Code: http.StatusTooManyRequests}),
			expectedErrCode: util.ErrCodePtr(codes.ResourceExhausted),
		},
		{
			name:            "apierror.APIError  wrapped 400 http error",
			err:             fmt.Errorf("got error: %w", &googleapi.Error{Code: http.StatusBadRequest}),
			expectedErrCode: util.ErrCodePtr(codes.InvalidArgument),
		},
		{
			name:            "apierror.APIError  wrapped 403 http error",
			err:             fmt.Errorf("got error: %w", &googleapi.Error{Code: http.StatusForbidden}),
			expectedErrCode: util.ErrCodePtr(codes.PermissionDenied),
		},
		{
			name:            "RESOURCE_EXHAUSTED error",
			err:             fmt.Errorf("got error: RESOURCE_EXHAUSTED: Operation rate exceeded"),
			expectedErrCode: util.ErrCodePtr(codes.ResourceExhausted),
		},
		{
			name:            "deadline exceeded error",
			err:             context.DeadlineExceeded,
			expectedErrCode: util.ErrCodePtr(codes.DeadlineExceeded),
		},
		{
			name:            "contains 'context deadline exceeded'",
			err:             fmt.Errorf("got error: %w", context.DeadlineExceeded),
			expectedErrCode: util.ErrCodePtr(codes.DeadlineExceeded),
		},
		{
			name:            "context canceled error",
			err:             context.Canceled,
			expectedErrCode: util.ErrCodePtr(codes.Canceled),
		},
		{
			name:            "contains 'context canceled'",
			err:             fmt.Errorf("got error: %w", context.Canceled),
			expectedErrCode: util.ErrCodePtr(codes.Canceled),
		},
		{
			name:            "does not contain 'context canceled' or 'context deadline exceeded'",
			err:             fmt.Errorf("unknown error"),
			expectedErrCode: util.ErrCodePtr(codes.Internal),
		},
		{
			name:            "404 googleapi error",
			err:             &googleapi.Error{Code: http.StatusNotFound},
			expectedErrCode: util.ErrCodePtr(codes.NotFound),
		},
		{
			name:            "wrapped 404 googleapi error",
			err:             fmt.Errorf("got error: %w", &googleapi.Error{Code: http.StatusNotFound}),
			expectedErrCode: util.ErrCodePtr(codes.NotFound),
		},
		{
			name:            "status error with Aborted error code",
			err:             status.Error(codes.Aborted, "aborted error"),
			expectedErrCode: util.ErrCodePtr(codes.Aborted),
		},
		{
			name:            "nil error",
			err:             nil,
			expectedErrCode: nil,
		},
		{
			name:            "Filestore system limit error",
			err:             fmt.Errorf("got error: System limit for internal resources has been reached"),
			expectedErrCode: util.ErrCodePtr(codes.ResourceExhausted),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			errCode := codeForError(test.err)
			if (test.expectedErrCode == nil) != (errCode == nil) {
				t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
			}
			if test.expectedErrCode != nil && *errCode != *test.expectedErrCode {
				t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
			}
		})
	}
}

func TestStatusError(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		expectedErr error
	}{
		{
			name:        "404 googleapi error",
			err:         &googleapi.Error{Code: http.StatusNotFound},
			expectedErr: status.Error(codes.NotFound, ""),
		},
		{
			name:        "nil error",
			err:         nil,
			expectedErr: nil,
		},
	}

	for _, test := range cases {
		err := StatusError(test.err)
		if (test.expectedErr == nil) != (err == nil) {
			t.Errorf("test %v failed: got %v, expected %v", test.name, err, test.expectedErr)
		}
	}
}

func TestIsUserError(t *testing.T) {
	cases := []struct {
		name            string
		err             error
		expectedErrCode *codes.Code
	}{
		{
			name:            "nil error",
			err:             nil,
			expectedErrCode: nil,
		},
		{
			name:            "RESOURCE_EXHAUSTED error",
			err:             fmt.Errorf("got error: RESOURCE_EXHAUSTED: Operation rate exceeded"),
			expectedErrCode: util.ErrCodePtr(codes.ResourceExhausted),
		},
		{
			name:            "INVALID_ARGUMENT error",
			err:             fmt.Errorf("got error: INVALID_ARGUMENT"),
			expectedErrCode: util.ErrCodePtr(codes.InvalidArgument),
		},
		{
			name:            "PERMISSION_DENIED error",
			err:             fmt.Errorf("got error: PERMISSION_DENIED"),
			expectedErrCode: util.ErrCodePtr(codes.PermissionDenied),
		},
		{
			name:            "NOT_FOUND error",
			err:             fmt.Errorf("got error: NOT_FOUND"),
			expectedErrCode: util.ErrCodePtr(codes.NotFound),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			errCode := isUserOperationError(test.err)
			if (test.expectedErrCode == nil) != (errCode == nil) {
				t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
			}
			if test.expectedErrCode != nil && *errCode != *test.expectedErrCode {
				t.Errorf("test %v failed: got %v, expected %v", test.name, errCode, test.expectedErrCode)
			}
		})
	}
}

func TestCreateVolumePoolVolume(t *testing.T) {
	parentPool := "projects/test-project/locations/us-central1/volumePools/test-pool"
	volID := "vol-123"

	volName := fmt.Sprintf("%s/volumes/%s", parentPool, volID)

	tests := []struct {
		name         string
		quotaMib     int64
		responseCode int
		responseBody string
		// expectedRequestQuota is the quotaMib that the request must carry,
		// or "" for none. Like every protobuf int64 field, it is a JSON
		// string.
		expectedRequestQuota string
		// If noResponse is set, the API doesn't respond until the call gives
		// up, which it does after a short deadline.
		noResponse bool
		// wantCode is the code that StatusError gives the error that
		// CreateVolumePoolVolume must return, and wantErrMessage a part of
		// the error's message, such as the API's error message, that it must
		// keep.
		wantCode       codes.Code
		wantErrMessage string
		expected       *PoolVolume
	}{
		{
			name:         "volume pool's default quota",
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_123"}, "quotaMib": "1024"}`, volName),
			expected:     &PoolVolume{Name: volName, IpAddress: "10.0.0.1", MountName: "vol_123", QuotaMib: 1024},
		},
		{
			name:                 "requested quota",
			quotaMib:             5120,
			responseCode:         http.StatusOK,
			responseBody:         fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_123"}, "quotaMib": "5120"}`, volName),
			expectedRequestQuota: `"5120"`,
			expected:             &PoolVolume{Name: volName, IpAddress: "10.0.0.1", MountName: "vol_123", QuotaMib: 5120},
		},
		{
			name:                 "response without a quota",
			quotaMib:             5120,
			responseCode:         http.StatusOK,
			responseBody:         fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_123"}}`, volName),
			expectedRequestQuota: `"5120"`,
			expected:             &PoolVolume{Name: volName, IpAddress: "10.0.0.1", MountName: "vol_123"},
		},
		{
			name:                 "api error response",
			quotaMib:             5120,
			responseCode:         http.StatusBadRequest,
			expectedRequestQuota: `"5120"`,
			wantCode:             codes.InvalidArgument,
		},
		// Error responses in the API's format, and the codes that the CO gets
		// for them.
		{
			name:                 "volume quota updates not enabled",
			quotaMib:             5120,
			responseCode:         http.StatusBadRequest,
			responseBody:         `{"error": {"code": 400, "message": "Volume Quota Update API is not enabled", "status": "FAILED_PRECONDITION"}}`,
			expectedRequestQuota: `"5120"`,
			// StatusError alone is unchanged; the driver maps
			// IsFailedPreconditionErr to codes.FailedPrecondition.
			wantCode:       codes.InvalidArgument,
			wantErrMessage: "Volume Quota Update API is not enabled",
		},
		{
			name:                 "resource exhausted",
			quotaMib:             5120,
			responseCode:         http.StatusTooManyRequests,
			responseBody:         `{"error": {"code": 429, "message": "Resource has been exhausted (e.g. check quota).", "status": "RESOURCE_EXHAUSTED"}}`,
			expectedRequestQuota: `"5120"`,
			wantCode:             codes.ResourceExhausted,
			wantErrMessage:       "Resource has been exhausted (e.g. check quota).",
		},
		{
			name:                 "volume already exists",
			quotaMib:             5120,
			responseCode:         http.StatusConflict,
			responseBody:         `{"error": {"code": 409, "message": "Requested entity already exists", "status": "ALREADY_EXISTS"}}`,
			expectedRequestQuota: `"5120"`,
			wantCode:             codes.Internal,
			wantErrMessage:       "Requested entity already exists",
		},
		// A resize makes the API slower to respond. A call whose deadline
		// passes first fails with DeadlineExceeded.
		{
			name:                 "no response before the deadline",
			quotaMib:             5120,
			noResponse:           true,
			expectedRequestQuota: `"5120"`,
			wantCode:             codes.DeadlineExceeded,
			wantErrMessage:       "context deadline exceeded",
		},
		{
			// The caller checks whether the volume can be mounted.
			name:         "WARM volume without mount point is returned",
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "state": "WARM", "quotaMib": "1024"}`, volName),
			expected:     &PoolVolume{Name: volName, State: VolumePoolVolumeStateWarm, QuotaMib: 1024},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				expectedPath := fmt.Sprintf("/v1beta1/%s/volumes", parentPool)
				if r.URL.Path != expectedPath {
					t.Errorf("expected URL path %q, got %q", expectedPath, r.URL.Path)
				}
				if r.Method != http.MethodPost {
					t.Errorf("expected method %s, got %s", http.MethodPost, r.Method)
				}
				if r.URL.Query().Get("volumeId") != volID {
					t.Errorf("expected volumeId %q, got %q", volID, r.URL.Query().Get("volumeId"))
				}

				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("failed to read request body: %v", err)
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Errorf("failed to decode request body %s: %v", raw, err)
				}
				// The description keeps the request body from being empty
				// when no quota is sent, so the body is the same as before
				// quotas were sent.
				if tc.quotaMib == 0 {
					if want := `{"description":"Provisioned by GCP Filestore CSI driver"}`; strings.TrimSpace(string(raw)) != want {
						t.Errorf("request body = %s, want %s", raw, want)
					}
				} else if keys := slices.Sorted(maps.Keys(body)); !slices.Equal(keys, []string{"description", "quotaMib"}) {
					t.Errorf("request body = %s, want only a description and quotaMib", raw)
				}
				if got, want := string(body["description"]), `"Provisioned by GCP Filestore CSI driver"`; got != want {
					t.Errorf("request body = %s, want description = %s", raw, want)
				}
				if got := string(body["quotaMib"]); got != tc.expectedRequestQuota {
					t.Errorf("request body = %s, want quotaMib = %s", raw, tc.expectedRequestQuota)
				}

				if tc.noResponse {
					// Hold the request until the caller gives up.
					<-r.Context().Done()
					return
				}
				w.WriteHeader(tc.responseCode)
				fmt.Fprint(w, tc.responseBody)
			}))
			defer server.Close()

			ctx := context.Background()
			manager := newVolumePoolTestManager(t, server)

			callCtx := ctx
			if tc.noResponse {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			resp, err := manager.CreateVolumePoolVolume(callCtx, parentPool, volID, tc.quotaMib)
			if tc.wantCode != codes.OK {
				if st := status.Convert(StatusError(err)); st.Code() != tc.wantCode || !strings.Contains(st.Message(), tc.wantErrMessage) {
					t.Errorf("CreateVolumePoolVolume() error = %v (code %v), want code %v and a message containing %q", err, st.Code(), tc.wantCode, tc.wantErrMessage)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(resp, tc.expected); diff != "" {
				t.Errorf("unexpected volume pool: %s", diff)
			}
		})
	}
}

// TestFakeCreateVolumePoolVolume_Quota checks that the fake creates volume pool
// volumes with the requested quota, or with the API's default volume quota, and
// refuses the quotas that the API refuses.
func TestFakeCreateVolumePoolVolume_Quota(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	for _, tc := range []struct {
		name         string
		quotaMib     int64
		wantQuotaMib int64
		wantErr      bool
	}{
		{name: "no quota", quotaMib: 0, wantQuotaMib: 1024},
		{name: "minimum quota", quotaMib: MinVolumePoolVolumeQuotaMib, wantQuotaMib: 100},
		{name: "maximum quota", quotaMib: MaxVolumePoolVolumeQuotaMib, wantQuotaMib: 102400},
		{name: "below the minimum quota", quotaMib: MinVolumePoolVolumeQuotaMib - 1, wantErr: true},
		{name: "above the maximum quota", quotaMib: MaxVolumePoolVolumeQuotaMib + 1, wantErr: true},
		{name: "negative quota", quotaMib: -1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewFakeService()
			if err != nil {
				t.Fatalf("NewFakeService() error = %v", err)
			}
			vol, err := s.CreateVolumePoolVolume(context.Background(), pool, "vol-1", tc.quotaMib)
			if tc.wantErr {
				const wantMessage = "quota_mib must be between 100 and 102400"
				if code := status.Code(StatusError(err)); code != codes.InvalidArgument || !strings.Contains(err.Error(), wantMessage) {
					t.Errorf("CreateVolumePoolVolume(quota %d) error = %v (code %v), want code %v and a message containing %q", tc.quotaMib, err, code, codes.InvalidArgument, wantMessage)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateVolumePoolVolume(quota %d) error = %v", tc.quotaMib, err)
			}
			if vol.QuotaMib != tc.wantQuotaMib {
				t.Errorf("CreateVolumePoolVolume(quota %d) QuotaMib = %d, want %d", tc.quotaMib, vol.QuotaMib, tc.wantQuotaMib)
			}
		})
	}
}

func TestDeleteVolumePoolVolume(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"

	tests := []struct {
		testName     string
		responseCode int
		responseBody string
		expectErr    bool
		expectSyntax bool
	}{
		{
			testName:     "successful release",
			responseCode: http.StatusOK,
			responseBody: "{}",
		},
		{
			testName:     "successful release with 204",
			responseCode: http.StatusNoContent,
		},
		{
			testName:     "empty body on 200 fails JSON decode",
			responseCode: http.StatusOK,
			responseBody: "",
			expectErr:    true,
			expectSyntax: true,
		},
		{
			testName:     "api error response",
			responseCode: http.StatusBadRequest,
			expectErr:    true,
		},
		// The API's 404 body has no "errors" list, so IsNotFoundErr wouldn't
		// match it, but IsHTTPNotFoundErr does. The caller decides whether a
		// missing volume counts as deleted.
		{
			testName:     "404 is an error",
			responseCode: http.StatusNotFound,
			responseBody: `{"error": {"code": 404, "message": "Resource not found.", "status": "NOT_FOUND"}}`,
			expectErr:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.testName, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				expectedPath := fmt.Sprintf("/v1beta1/%s", name)
				if r.URL.Path != expectedPath {
					t.Errorf("expected URL path %q, got %q", expectedPath, r.URL.Path)
				}
				if r.Method != http.MethodDelete {
					t.Errorf("expected method %s, got %s", http.MethodDelete, r.Method)
				}

				w.WriteHeader(tc.responseCode)
				fmt.Fprint(w, tc.responseBody)
			}))
			defer server.Close()

			ctx := context.Background()
			manager := newVolumePoolTestManager(t, server)

			err := manager.DeleteVolumePoolVolume(ctx, name)
			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				if tc.expectSyntax {
					var syntaxErr *json.SyntaxError
					if !errors.As(err, &syntaxErr) {
						t.Errorf("error = %v, want *json.SyntaxError", err)
					}
				}
				if tc.responseCode == http.StatusNotFound && !IsHTTPNotFoundErr(err) {
					t.Errorf("error = %v, want HTTP 404", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestExtractNfsShareExportOptionsSetsSourceNetwork(t *testing.T) {
	const network = "projects/test-project/global/networks/test-network"

	got := extractNfsShareExportOptions(
		[]*NfsExportOptions{
			{
				IpRanges: []string{"10.0.0.0/24"},
			},
		},
		network,
	)

	if len(got) != 1 {
		t.Fatalf("got %d options, want 1", len(got))
	}
	if got[0].Network != network {
		t.Errorf("got network %q, want %q", got[0].Network, network)
	}
}

func TestBuildPscConfig(t *testing.T) {
	cases := []struct {
		name            string
		endpointProject string
		want            *filev1beta1.PscConfig
	}{
		{
			name:            "empty endpoint project",
			endpointProject: "",
			want:            nil,
		},
		{
			name:            "with endpoint project",
			endpointProject: "service-proj",
			want: &filev1beta1.PscConfig{
				EndpointProject: "service-proj",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildPscConfig(tc.endpointProject)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("buildPscConfig(%q) returned unexpected diff (-want +got):\n%s", tc.endpointProject, diff)
			}
		})
	}
}

func TestExtractPscEndpointProject(t *testing.T) {
	cases := []struct {
		name          string
		networkConfig *filev1beta1.NetworkConfig
		want          string
	}{
		{
			name:          "nil NetworkConfig",
			networkConfig: nil,
			want:          "",
		},
		{
			name: "nil PscConfig",
			networkConfig: &filev1beta1.NetworkConfig{
				Network:     "net",
				ConnectMode: "DIRECT_PEERING",
			},
			want: "",
		},
		{
			name: "empty EndpointProject",
			networkConfig: &filev1beta1.NetworkConfig{
				Network:     "net",
				ConnectMode: "PRIVATE_SERVICE_CONNECT",
				PscConfig:   &filev1beta1.PscConfig{},
			},
			want: "",
		},
		{
			name: "with EndpointProject",
			networkConfig: &filev1beta1.NetworkConfig{
				Network:     "net",
				ConnectMode: "PRIVATE_SERVICE_CONNECT",
				PscConfig: &filev1beta1.PscConfig{
					EndpointProject: "service-proj",
				},
			},
			want: "service-proj",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPscEndpointProject(tc.networkConfig); got != tc.want {
				t.Errorf("extractPscEndpointProject() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCloudInstanceToServiceInstance_PscEndpointProject(t *testing.T) {
	cases := []struct {
		name      string
		pscConfig *filev1beta1.PscConfig
		want      string
	}{
		{
			name:      "nil PscConfig",
			pscConfig: nil,
			want:      "",
		},
		{
			name: "with EndpointProject",
			pscConfig: &filev1beta1.PscConfig{
				EndpointProject: "service-proj",
			},
			want: "service-proj",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := &filev1beta1.Instance{
				Name:       "projects/proj/locations/loc/instances/name",
				Tier:       "tier",
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol", CapacityGb: 10}},
				Networks: []*filev1beta1.NetworkConfig{
					{
						Network:     "net",
						ConnectMode: "PRIVATE_SERVICE_CONNECT",
						PscConfig:   tc.pscConfig,
					},
				},
			}

			si, err := cloudInstanceToServiceInstance(inst)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if si.Network.PscEndpointProject != tc.want {
				t.Errorf("got PscEndpointProject %q, want %q", si.Network.PscEndpointProject, tc.want)
			}
		})
	}
}

func TestCloudInstanceToMultishareInstance_PscEndpointProject(t *testing.T) {
	cases := []struct {
		name      string
		pscConfig *filev1beta1.PscConfig
		want      string
	}{
		{
			name:      "nil PscConfig",
			pscConfig: nil,
			want:      "",
		},
		{
			name: "with EndpointProject",
			pscConfig: &filev1beta1.PscConfig{
				EndpointProject: "service-proj",
			},
			want: "service-proj",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/name",
				Tier: "ENTERPRISE",
				Networks: []*filev1beta1.NetworkConfig{
					{
						Network:     "net",
						ConnectMode: "PRIVATE_SERVICE_CONNECT",
						IpAddresses: []string{"1.2.3.4"},
						PscConfig:   tc.pscConfig,
					},
				},
			}

			mi, err := cloudInstanceToMultishareInstance(inst)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if mi.Network.PscEndpointProject != tc.want {
				t.Errorf("got PscEndpointProject %q, want %q", mi.Network.PscEndpointProject, tc.want)
			}
		})
	}
}

func TestIsAbortedErr(t *testing.T) {
	const contentionMsg = `Resource is in an invalid state for update: "concurrency contention: bind volume, please retry"`
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
		},
		{
			name: "non-googleapi error",
			err:  fmt.Errorf("ABORTED"),
		},
		{
			name: "409 ABORTED",
			err:  FakeVolumePoolError(http.StatusConflict, "ABORTED", contentionMsg),
			want: true,
		},
		{
			name: "wrapped 409 ABORTED",
			err:  fmt.Errorf("create volume: %w", FakeVolumePoolError(http.StatusConflict, "ABORTED", contentionMsg)),
			want: true,
		},
		{
			name: "409 ALREADY_EXISTS",
			err:  FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists"),
		},
		{
			name: "409 without a status in the body",
			err:  &googleapi.Error{Code: http.StatusConflict, Body: `{"error":{"code":409,"message":"conflict"}}`},
		},
		{
			name: "409 with a non-JSON body",
			err:  &googleapi.Error{Code: http.StatusConflict, Body: "conflict"},
		},
		{
			name: "429 RESOURCE_EXHAUSTED",
			err:  FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "no available volumes in the pool"),
		},
		{
			name: "non-409 that claims ABORTED",
			err:  FakeVolumePoolError(http.StatusInternalServerError, "ABORTED", "aborted"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAbortedErr(tc.err); got != tc.want {
				t.Errorf("IsAbortedErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestStatusErrorHTTPConflictUnchanged guards the shared mapping used by the
// Basic, Zonal, Enterprise and multishare paths: an HTTP 409 still maps to
// codes.Internal whatever its canonical status. Only the Volume Pool path maps
// 409 ABORTED to codes.Aborted (see volumePoolStatusError in pkg/csi_driver).
func TestStatusErrorHTTPConflictUnchanged(t *testing.T) {
	for _, canonicalStatus := range []string{"ABORTED", "ALREADY_EXISTS"} {
		err := FakeVolumePoolError(http.StatusConflict, canonicalStatus, "conflict")
		if got := status.Code(StatusError(err)); got != codes.Internal {
			t.Errorf("StatusError(409 %s) code = %v, want %v", canonicalStatus, got, codes.Internal)
		}
	}
}

// TestVolumePoolVolumeHTTPErrors checks the errors that CreateVolumePoolVolume,
// GetVolumePoolVolume and DeleteVolumePoolVolume return for Filestore error
// responses, as parsed by googleapi.CheckResponse.
func TestVolumePoolVolumeHTTPErrors(t *testing.T) {
	parentPool := "projects/test-project/locations/us-central1/volumePools/test-pool"
	volID := "vol-123"

	tests := []struct {
		name            string
		httpCode        int
		canonicalStatus string
		wantAborted     bool
		wantExists      bool
		wantFailedPrec  bool
		wantStatusCode  codes.Code
	}{
		{
			name:            "409 ABORTED (pool contention)",
			httpCode:        http.StatusConflict,
			canonicalStatus: "ABORTED",
			wantAborted:     true,
			// StatusError alone is unchanged; the driver maps IsAbortedErr to codes.Aborted.
			wantStatusCode: codes.Internal,
		},
		{
			name:            "409 ALREADY_EXISTS",
			httpCode:        http.StatusConflict,
			canonicalStatus: "ALREADY_EXISTS",
			wantExists:      true,
			// StatusError alone is unchanged; the driver gets the existing volume on IsAlreadyExistsErr.
			wantStatusCode: codes.Internal,
		},
		{
			name:            "429 RESOURCE_EXHAUSTED",
			httpCode:        http.StatusTooManyRequests,
			canonicalStatus: "RESOURCE_EXHAUSTED",
			wantStatusCode:  codes.ResourceExhausted,
		},
		{
			name:            "400 INVALID_ARGUMENT",
			httpCode:        http.StatusBadRequest,
			canonicalStatus: "INVALID_ARGUMENT",
			wantStatusCode:  codes.InvalidArgument,
		},
		{
			name:            "400 FAILED_PRECONDITION",
			httpCode:        http.StatusBadRequest,
			canonicalStatus: "FAILED_PRECONDITION",
			wantFailedPrec:  true,
			// StatusError alone is unchanged; the driver maps
			// IsFailedPreconditionErr to codes.FailedPrecondition.
			wantStatusCode: codes.InvalidArgument,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.httpCode)
				fmt.Fprint(w, FakeVolumePoolError(tc.httpCode, tc.canonicalStatus, "test error").Body)
			}))
			defer server.Close()

			ctx := context.Background()
			manager := newVolumePoolTestManager(t, server)

			calls := map[string]func() error{
				"CreateVolumePoolVolume": func() error {
					_, err := manager.CreateVolumePoolVolume(ctx, parentPool, volID, 0)
					return err
				},
				"GetVolumePoolVolume": func() error {
					_, err := manager.GetVolumePoolVolume(ctx, parentPool+"/volumes/"+volID)
					return err
				},
				"DeleteVolumePoolVolume": func() error {
					return manager.DeleteVolumePoolVolume(ctx, parentPool+"/volumes/"+volID)
				},
				"UpdateVolumePoolVolumeIpAcls": func() error {
					_, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, parentPool+"/volumes/"+volID, nil)
					return err
				},
				"UpdateVolumePoolVolumeState": func() error {
					_, err := manager.UpdateVolumePoolVolumeState(ctx, parentPool+"/volumes/"+volID, VolumePoolVolumeStateCold, nil)
					return err
				},
				"UnfreezeVolumePoolVolume": func() error {
					_, err := manager.UnfreezeVolumePoolVolume(ctx, parentPool+"/volumes/"+volID, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
					return err
				},
			}
			for callName, call := range calls {
				err := call()
				if err == nil {
					t.Fatalf("%s: expected error, got nil", callName)
				}
				if got := IsAbortedErr(err); got != tc.wantAborted {
					t.Errorf("%s: IsAbortedErr(%v) = %v, want %v", callName, err, got, tc.wantAborted)
				}
				if got := IsAlreadyExistsErr(err); got != tc.wantExists {
					t.Errorf("%s: IsAlreadyExistsErr(%v) = %v, want %v", callName, err, got, tc.wantExists)
				}
				if got := IsFailedPreconditionErr(err); got != tc.wantFailedPrec {
					t.Errorf("%s: IsFailedPreconditionErr(%v) = %v, want %v", callName, err, got, tc.wantFailedPrec)
				}
				if got := status.Code(StatusError(err)); got != tc.wantStatusCode {
					t.Errorf("%s: StatusError(%v) code = %v, want %v", callName, err, got, tc.wantStatusCode)
				}
			}
		})
	}
}

func TestIsAlreadyExistsErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
		},
		{
			name: "409 ALREADY_EXISTS",
			err:  FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists"),
			want: true,
		},
		{
			name: "wrapped 409 ALREADY_EXISTS",
			err:  fmt.Errorf("create volume: %w", FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists")),
			want: true,
		},
		{
			name: "409 ABORTED",
			err:  FakeVolumePoolError(http.StatusConflict, "ABORTED", "contention"),
		},
		{
			name: "409 without a status in the body",
			err:  &googleapi.Error{Code: http.StatusConflict, Body: `{"error":{"code":409,"message":"conflict"}}`},
		},
		{
			name: "non-409 that claims ALREADY_EXISTS",
			err:  FakeVolumePoolError(http.StatusBadRequest, "ALREADY_EXISTS", "exists"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAlreadyExistsErr(tc.err); got != tc.want {
				t.Errorf("IsAlreadyExistsErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsFailedPreconditionErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
		},
		{
			name: "400 FAILED_PRECONDITION",
			err:  FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume cannot be deleted: another operation is in progress on it"),
			want: true,
		},
		{
			name: "wrapped 400 FAILED_PRECONDITION",
			err:  fmt.Errorf("delete volume: %w", FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume cannot be deleted in its current state")),
			want: true,
		},
		{
			name: "400 INVALID_ARGUMENT",
			err:  FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "invalid volume ID"),
		},
		{
			name: "409 FAILED_PRECONDITION",
			err:  FakeVolumePoolError(http.StatusConflict, "FAILED_PRECONDITION", "conflict"),
		},
		{
			name: "400 without a body",
			err:  &googleapi.Error{Code: http.StatusBadRequest},
		},
		{
			name: "400 with a body that isn't JSON",
			err:  &googleapi.Error{Code: http.StatusBadRequest, Body: "<html>FAILED_PRECONDITION</html>"},
		},
		{
			name: "non-googleapi error that mentions FAILED_PRECONDITION",
			err:  errors.New("googleapi: Error 400: FAILED_PRECONDITION"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsFailedPreconditionErr(tc.err); got != tc.want {
				t.Errorf("IsFailedPreconditionErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIsHTTPTooManyRequestsErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
		},
		{
			name: "429 RESOURCE_EXHAUSTED",
			err:  FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "no available volumes in the pool"),
			want: true,
		},
		{
			// Any 429 counts, whatever its body says.
			name: "429 without a body",
			err:  &googleapi.Error{Code: http.StatusTooManyRequests},
			want: true,
		},
		{
			name: "wrapped 429",
			err:  fmt.Errorf("create volume: %w", FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "quota exceeded")),
			want: true,
		},
		{
			name: "non-googleapi error that mentions 429",
			err:  errors.New("googleapi: Error 429: RESOURCE_EXHAUSTED"),
		},
		{
			name: "409 ALREADY_EXISTS",
			err:  FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "volume already exists"),
		},
		{
			name: "403 that claims RESOURCE_EXHAUSTED",
			err:  FakeVolumePoolError(http.StatusForbidden, "RESOURCE_EXHAUSTED", "denied"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsHTTPTooManyRequestsErr(tc.err); got != tc.want {
				t.Errorf("IsHTTPTooManyRequestsErr(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestGetVolumePoolVolume(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"

	tests := []struct {
		testName     string
		responseCode int
		responseBody string
		expectErr    bool
		expected     *PoolVolume
	}{
		{
			testName:     "volume with mount point",
			responseCode: http.StatusOK,
			responseBody: `{"name":"` + name + `","state":"HOT","quotaMib":"1024","mountPoint":{"ipAddress":"10.0.0.1","mountName":"vol_123"}}`,
			expected: &PoolVolume{
				Name:      name,
				IpAddress: "10.0.0.1",
				MountName: "vol_123",
				State:     VolumePoolVolumeStateHot,
				QuotaMib:  1024,
			},
		},
		{
			// The caller checks whether the volume can be mounted.
			testName:     "volume without mount point is returned",
			responseCode: http.StatusOK,
			responseBody: `{"name":"` + name + `","state":"WARM"}`,
			expected:     &PoolVolume{Name: name, State: VolumePoolVolumeStateWarm},
		},
		{
			testName:     "not found",
			responseCode: http.StatusNotFound,
			responseBody: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found").Body,
			expectErr:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.testName, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				expectedPath := fmt.Sprintf("/v1beta1/%s", name)
				if r.URL.Path != expectedPath {
					t.Errorf("expected URL path %q, got %q", expectedPath, r.URL.Path)
				}
				if r.Method != http.MethodGet {
					t.Errorf("expected method %s, got %s", http.MethodGet, r.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.responseCode)
				fmt.Fprint(w, tc.responseBody)
			}))
			defer server.Close()

			ctx := context.Background()
			manager := newVolumePoolTestManager(t, server)

			got, err := manager.GetVolumePoolVolume(ctx, name)
			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.expected, got); diff != "" {
				t.Errorf("unexpected volume (-want +got):\n%s", diff)
			}
		})
	}
}

// TestVolumePoolRequestEscaping checks that resource names and the volume ID
// can't change the request path or add a query.
func TestVolumePoolRequestEscaping(t *testing.T) {
	const parentPool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	var gotPath, gotRawQuery, gotVolumeID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRawQuery, gotVolumeID = r.URL.EscapedPath(), r.URL.RawQuery, r.URL.Query().Get("volumeId")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "not found").Body)
	}))
	defer server.Close()
	ctx := context.Background()
	manager := newVolumePoolTestManager(t, server)

	if _, err := manager.GetVolumePoolVolume(ctx, parentPool+"/volumes/?x#y"); !IsHTTPNotFoundErr(err) {
		t.Fatalf("GetVolumePoolVolume error = %v, want HTTP 404", err)
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"/volumes/%3Fx%23y", "alt=json&prettyPrint=false"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("GET path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
	if _, err := manager.CreateVolumePoolVolume(ctx, parentPool, "a&b=c", 0); err == nil {
		t.Fatal("CreateVolumePoolVolume succeeded, want an error")
	}
	if gotVolumeID != "a&b=c" {
		t.Errorf("POST volumeId = %q, want %q", gotVolumeID, "a&b=c")
	}
	if _, err := manager.CreateVolumePoolVolume(ctx, parentPool+"?z", "vol-1", 0); err == nil {
		t.Fatal("CreateVolumePoolVolume succeeded, want an error")
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"%3Fz/volumes", "alt=json&prettyPrint=false&volumeId=vol-1"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("POST path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
	// DeleteVolumePoolVolume returns HTTP 404 as an error.
	if err := manager.DeleteVolumePoolVolume(ctx, parentPool+"/volumes/?x#y"); !IsHTTPNotFoundErr(err) {
		t.Fatalf("DeleteVolumePoolVolume error = %v, want HTTP 404", err)
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"/volumes/%3Fx%23y", "alt=json&prettyPrint=false"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("DELETE path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
	if _, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, parentPool+"/volumes/?x#y", nil); !IsHTTPNotFoundErr(err) {
		t.Fatalf("UpdateVolumePoolVolumeIpAcls error = %v, want HTTP 404", err)
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"/volumes/%3Fx%23y", "alt=json&prettyPrint=false&updateMask=ipAcls"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("PATCH path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
	if _, err := manager.UpdateVolumePoolVolumeState(ctx, parentPool+"/volumes/?x#y", VolumePoolVolumeStateCold, nil); !IsHTTPNotFoundErr(err) {
		t.Fatalf("UpdateVolumePoolVolumeState error = %v, want HTTP 404", err)
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"/volumes/%3Fx%23y", "alt=json&prettyPrint=false&updateMask=state%2CipAcls"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("PATCH path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
	if _, err := manager.UnfreezeVolumePoolVolume(ctx, parentPool+"/volumes/?x#y", []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); !IsHTTPNotFoundErr(err) {
		t.Fatalf("UnfreezeVolumePoolVolume error = %v, want HTTP 404", err)
	}
	if wantPath, wantQuery := "/v1beta1/"+parentPool+"/volumes/%3Fx%23y:unfreeze", "alt=json&prettyPrint=false"; gotPath != wantPath || gotRawQuery != wantQuery {
		t.Errorf("POST path %q query %q, want %q and %q", gotPath, gotRawQuery, wantPath, wantQuery)
	}
}

// TestVolumePoolUnexpectedSuccessStatus checks that a 2xx status that a call
// doesn't expect is an error, never a nil volume with a nil error.
func TestVolumePoolUnexpectedSuccessStatus(t *testing.T) {
	const name = "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-1"
	for _, code := range []int{http.StatusAccepted, http.StatusNoContent, http.StatusPartialContent} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			if code != http.StatusNoContent {
				_, _ = io.WriteString(w, "{}")
			}
		}))
		ctx := context.Background()
		manager := newVolumePoolTestManager(t, server)
		wantErr := fmt.Sprintf("unexpected HTTP status %d", code)
		if vol, err := manager.GetVolumePoolVolume(ctx, name); err == nil || vol != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("GetVolumePoolVolume with HTTP %d = %v, %v; want nil and error containing %q", code, vol, err, wantErr)
		}
		if vol, err := manager.CreateVolumePoolVolume(ctx, "projects/test-project/locations/us-central1/volumePools/test-pool", "vol-1", 0); err == nil || vol != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("CreateVolumePoolVolume with HTTP %d = %v, %v; want nil and error containing %q", code, vol, err, wantErr)
		}
		if vol, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, name, nil); err == nil || vol != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("UpdateVolumePoolVolumeIpAcls with HTTP %d = %v, %v; want nil and error containing %q", code, vol, err, wantErr)
		}
		if vol, err := manager.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateCold, nil); err == nil || vol != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("UpdateVolumePoolVolumeState with HTTP %d = %v, %v; want nil and error containing %q", code, vol, err, wantErr)
		}
		if vol, err := manager.UnfreezeVolumePoolVolume(ctx, name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil || vol != nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("UnfreezeVolumePoolVolume with HTTP %d = %v, %v; want nil and error containing %q", code, vol, err, wantErr)
		}
		// HTTP 204 is a valid response to a delete.
		if code != http.StatusNoContent {
			if err := manager.DeleteVolumePoolVolume(ctx, name); err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("DeleteVolumePoolVolume with HTTP %d = %v; want error containing %q", code, err, wantErr)
			}
		}
		server.Close()
	}
}

// TestFakeVolumePoolFullPoolBeforeName checks that the fake, like Filestore,
// reports a full pool before an existing volume ID.
func TestFakeVolumePoolFullPoolBeforeName(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/" + FakeVolumePoolExhausted + "-pool"
	svc, err := NewFakeService()
	if err != nil {
		t.Fatal(err)
	}
	fake := svc.(*fakeServiceManager)
	fake.allocatedVolumes[pool+"/volumes/vol-1"] = &PoolVolume{Name: pool + "/volumes/vol-1", IpAddress: "10.1.1.1", MountName: "vol_1", State: VolumePoolVolumeStateHot}
	_, err = fake.CreateVolumePoolVolume(context.Background(), pool, "vol-1", 0)
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) || googleErr.Code != http.StatusTooManyRequests {
		t.Errorf("CreateVolumePoolVolume for an existing ID in a full pool: error = %v, want HTTP 429", err)
	}
	// The fake's 404 has no error reason, like Filestore's.
	_, err = fake.GetVolumePoolVolume(context.Background(), pool+"/volumes/missing")
	if !IsHTTPNotFoundErr(err) || IsNotFoundErr(err) {
		t.Errorf("GetVolumePoolVolume for a missing volume: error = %v, want an HTTP 404 without an error reason", err)
	}
}

func TestCreateBackupURI(t *testing.T) {
	cases := []struct {
		name            string
		serviceLocation string
		backupLocation  string
		wantRegion      string
		wantErr         bool
	}{
		{name: "us-central1 region", serviceLocation: "us-central1", wantRegion: "us-central1"},
		{name: "europe-west4 region", serviceLocation: "europe-west4", wantRegion: "europe-west4"},
		{name: "northamerica-northeast1 region", serviceLocation: "northamerica-northeast1", wantRegion: "northamerica-northeast1"},
		{name: "me-central2 region", serviceLocation: "me-central2", wantRegion: "me-central2"},
		{name: "three-token region", serviceLocation: "us-east-west1", wantRegion: "us-east-west1"},
		{name: "three-token zone", serviceLocation: "us-central1-a", wantRegion: "us-central1"},
		{name: "four-token zone", serviceLocation: "us-east-west1-b", wantRegion: "us-east-west1"},
		{name: "explicit backupLocation override", serviceLocation: "us-east-west1-b", backupLocation: "us-central1", wantRegion: "us-central1"},
		{name: "explicit three-token override", serviceLocation: "us-central1-a", backupLocation: "us-east-west1", wantRegion: "us-east-west1"},
		{name: "explicit zone rejected", serviceLocation: "us-east-west1-b", backupLocation: "us-east-west1-b", wantErr: true},
		{name: "invalid multi-token location", serviceLocation: "us-central1-1-2-3", wantErr: true},
		{name: "global rejected", serviceLocation: "us-central1-a", backupLocation: "global", wantErr: true},
		{name: "single token rejected", serviceLocation: "us", wantErr: true},
		{name: "empty location", serviceLocation: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURI, uriRegion, err := CreateBackupURI(tc.serviceLocation, "test-proj", "bk-1", tc.backupLocation)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CreateBackupURI(%q, %q) err = %v, wantErr %v", tc.serviceLocation, tc.backupLocation, err, tc.wantErr)
			}
			if !tc.wantErr {
				wantURI := "projects/test-proj/locations/" + tc.wantRegion + "/backups/bk-1"
				if uriRegion != tc.wantRegion || gotURI != wantURI {
					t.Errorf("got (%q, %q), want (%q, %q)", gotURI, uriRegion, wantURI, tc.wantRegion)
				}
			}
		})
	}
}

func TestWaitForOp_ContextAndTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&filev1beta1.Operation{Name: r.URL.Path, Done: false})
	}))
	defer ts.Close()

	svc, err := filev1beta1.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	mgr := &gcfsServiceManager{
		operationsService:            filev1beta1.NewProjectsLocationsOperationsService(svc),
		multishareOperationsServices: filev1beta1.NewProjectsLocationsOperationsService(svc),
	}

	const opName = "projects/p/locations/us-central1-c/operations/op-1"
	for _, tc := range []struct {
		name string
		wait func(context.Context) error
	}{
		{"waitForOp", func(ctx context.Context) error { return mgr.waitForOp(ctx, &filev1beta1.Operation{Name: opName}) }},
		{"WaitForOpWithOpts", func(ctx context.Context) error {
			return mgr.WaitForOpWithOpts(ctx, opName, PollOpts{Interval: 5 * time.Second, Timeout: 5 * time.Minute})
		}},
	} {
		t.Run(tc.name+" cancel", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(20*time.Millisecond, cancel)
			start := time.Now()
			err := tc.wait(ctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if time.Since(start) >= time.Second {
				t.Fatalf("wait took %v after cancel, want < 1s", time.Since(start))
			}
			if got := status.Code(StatusError(err)); got != codes.Canceled {
				t.Errorf("StatusError code = %v, want %v", got, codes.Canceled)
			}
		})
	}

	t.Run("WaitForOpWithOpts driver timeout", func(t *testing.T) {
		err := mgr.WaitForOpWithOpts(context.Background(), opName, PollOpts{Interval: 10 * time.Millisecond, Timeout: 50 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if got := status.Code(StatusError(err)); got != codes.DeadlineExceeded {
			t.Errorf("StatusError code = %v, want %v", got, codes.DeadlineExceeded)
		}
		if !strings.Contains(err.Error(), opName) || !strings.Contains(err.Error(), "50ms") {
			t.Errorf("err = %q, want op name %q and timeout 50ms", err.Error(), opName)
		}
	})
}

// newVolumePoolTestManager returns a file service manager that sends its
// requests to server, and polls Volume Pool operations every millisecond, for
// at most 5 seconds.
func newVolumePoolTestManager(t *testing.T, server *httptest.Server) *gcfsServiceManager {
	t.Helper()
	return newVolumePoolTestManagerWithClient(t, server, server.Client())
}

// newVolumePoolTestManagerWithClient returns newVolumePoolTestManager's
// manager, sending its requests to server with client.
func newVolumePoolTestManagerWithClient(t *testing.T, server *httptest.Server, client *http.Client) *gcfsServiceManager {
	t.Helper()
	svc, err := newGCFSService("test", client, server.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second}))
	if err != nil {
		t.Fatalf("failed to create service client: %v", err)
	}
	return svc.(*gcfsServiceManager)
}

func TestUpdateVolumePoolVolumeIpAcls(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"
	nodeACL := VolumePoolNfsExportOptions{
		IpRanges:   []string{"10.128.0.11"},
		AccessMode: VolumePoolAccessModeReadWrite,
		SquashMode: VolumePoolSquashModeNoRoot,
	}

	tests := []struct {
		name         string
		acls         []VolumePoolNfsExportOptions
		responseCode int
		responseBody string
		wantBodyACLs string // the ipAcls JSON that the request must carry
		want         *PoolVolume
		// wantErr checks the error, which must be nil if wantErr is nil.
		wantErr func(error) bool
	}{
		{
			name:         "sets the IP ACLs",
			acls:         []VolumePoolNfsExportOptions{nodeACL},
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"}, "state": "HOT", "quotaMib": "1024", "ipAcls": [{"ipRanges": ["10.128.0.11"], "accessMode": "READ_WRITE", "squashMode": "NO_ROOT_SQUASH"}]}`, name),
			wantBodyACLs: `[{"accessMode":"READ_WRITE","ipRanges":["10.128.0.11"],"squashMode":"NO_ROOT_SQUASH"}]`,
			want:         &PoolVolume{Name: name, IpAddress: "10.0.0.2", MountName: "vol_123", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: []VolumePoolNfsExportOptions{nodeACL}},
		},
		{
			name: "preserves all 7 NfsExportOptions fields on write",
			acls: []VolumePoolNfsExportOptions{{
				IpRanges:        []string{"10.128.0.11/32"},
				AccessMode:      VolumePoolAccessModeReadOnly,
				SquashMode:      "ROOT_SQUASH",
				AnonUid:         1000,
				AnonGid:         2000,
				SecurityFlavors: []string{VolumePoolSecurityFlavorAuthSys},
				Network:         "default",
			}},
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"}, "state": "HOT", "quotaMib": "1024", "ipAcls": [{"ipRanges": ["10.128.0.11/32"], "accessMode": "READ_ONLY", "squashMode": "ROOT_SQUASH", "anonUid": "1000", "anonGid": "2000", "securityFlavors": ["AUTH_SYS"], "network": "default"}]}`, name),
			wantBodyACLs: `[{"accessMode":"READ_ONLY","anonGid":"2000","anonUid":"1000","ipRanges":["10.128.0.11/32"],"network":"default","securityFlavors":["AUTH_SYS"],"squashMode":"ROOT_SQUASH"}]`,
			want: &PoolVolume{
				Name:      name,
				IpAddress: "10.0.0.2",
				MountName: "vol_123",
				State:     VolumePoolVolumeStateHot,
				QuotaMib:  1024,
				IpAcls: []VolumePoolNfsExportOptions{{
					IpRanges:        []string{"10.128.0.11/32"},
					AccessMode:      VolumePoolAccessModeReadOnly,
					SquashMode:      "ROOT_SQUASH",
					AnonUid:         1000,
					AnonGid:         2000,
					SecurityFlavors: []string{VolumePoolSecurityFlavorAuthSys},
					Network:         "default",
				}},
			},
		},
		{
			name:         "nil ACLs are sent as an empty list, which revokes all access",
			acls:         nil,
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"}, "state": "HOT"}`, name),
			wantBodyACLs: `[]`,
			want:         &PoolVolume{Name: name, IpAddress: "10.0.0.2", MountName: "vol_123", State: VolumePoolVolumeStateHot},
		},
		{
			name:         "volume is busy",
			acls:         []VolumePoolNfsExportOptions{nodeACL},
			responseCode: http.StatusBadRequest,
			responseBody: FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress").Body,
			wantBodyACLs: `[{"accessMode":"READ_WRITE","ipRanges":["10.128.0.11"],"squashMode":"NO_ROOT_SQUASH"}]`,
			wantErr:      IsFailedPreconditionErr,
		},
		{
			name:         "volume does not exist",
			acls:         []VolumePoolNfsExportOptions{nodeACL},
			responseCode: http.StatusNotFound,
			responseBody: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found").Body,
			wantBodyACLs: `[{"accessMode":"READ_WRITE","ipRanges":["10.128.0.11"],"squashMode":"NO_ROOT_SQUASH"}]`,
			wantErr:      IsHTTPNotFoundErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/v1beta1/"+name {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if got := r.URL.Query().Get("updateMask"); got != "ipAcls" {
					t.Errorf("updateMask = %q, want ipAcls", got)
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
				}
				if got := string(body["ipAcls"]); got != tc.wantBodyACLs {
					t.Errorf("request ipAcls = %s, want %s", got, tc.wantBodyACLs)
				}
				if got := string(body["name"]); got != fmt.Sprintf("%q", name) {
					t.Errorf("request name = %s, want %q", got, name)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.responseCode)
				fmt.Fprint(w, tc.responseBody)
			}))
			defer server.Close()
			manager := newVolumePoolTestManager(t, server)

			got, err := manager.UpdateVolumePoolVolumeIpAcls(context.Background(), name, tc.acls)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("UpdateVolumePoolVolumeIpAcls() error = %v, want nil", err)
				}
			} else if err == nil || !tc.wantErr(err) {
				t.Fatalf("UpdateVolumePoolVolumeIpAcls() error = %v, want an error that the classifier accepts", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("UpdateVolumePoolVolumeIpAcls() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestGetVolumePoolVolume_IpAcls checks that every field of an IP ACL entry is
// read (skipping nil JSON entries), so that publishing writes back the entries
// that it keeps unchanged.
func TestGetVolumePoolVolume_IpAcls(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"},
			"ipAcls": [null, {"ipRanges": ["10.128.0.11/32"], "accessMode": "READ_ONLY", "squashMode": "ROOT_SQUASH", "anonUid": "1000", "anonGid": "2000", "securityFlavors": ["AUTH_SYS"], "network": "default"}]}`, name)
	}))
	defer server.Close()
	manager := newVolumePoolTestManager(t, server)

	got, err := manager.GetVolumePoolVolume(context.Background(), name)
	if err != nil {
		t.Fatalf("GetVolumePoolVolume() error = %v", err)
	}
	want := []VolumePoolNfsExportOptions{{
		IpRanges:        []string{"10.128.0.11/32"},
		AccessMode:      VolumePoolAccessModeReadOnly,
		SquashMode:      "ROOT_SQUASH",
		AnonUid:         1000,
		AnonGid:         2000,
		SecurityFlavors: []string{"AUTH_SYS"},
		Network:         "default",
	}}
	if diff := cmp.Diff(want, got.IpAcls); diff != "" {
		t.Errorf("IpAcls mismatch (-want +got):\n%s", diff)
	}
}

// fakeVolumePoolErrorStatus returns the HTTP code and the canonical status of
// err, an error that the fake built with FakeVolumePoolError, or 0 and "" for
// any other error.
func fakeVolumePoolErrorStatus(err error) (int, string) {
	var googleErr *googleapi.Error
	if !errors.As(err, &googleErr) {
		return 0, ""
	}
	var body struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(googleErr.Body), &body) != nil {
		return googleErr.Code, ""
	}
	return googleErr.Code, body.Error.Status
}

// The fake checks IP ACLs like the API does, and fails with the API's HTTP
// errors, so that tests can't put a volume in a state that the API would
// refuse, and the driver's error handling sees what it sees in production.
func TestFakeUpdateVolumePoolVolumeIpAcls(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	entry := func(ipRanges ...string) VolumePoolNfsExportOptions {
		return VolumePoolNfsExportOptions{
			IpRanges:        ipRanges,
			AccessMode:      VolumePoolAccessModeReadWrite,
			SquashMode:      VolumePoolSquashModeNoRoot,
			SecurityFlavors: []string{VolumePoolSecurityFlavorAuthSys},
		}
	}
	withAnonIDs := func(acl VolumePoolNfsExportOptions, squashMode string) VolumePoolNfsExportOptions {
		acl.SquashMode = squashMode
		acl.AnonUid, acl.AnonGid = 1000, 1001
		return acl
	}
	var tooMany []string
	for i := 1; i <= 65; i++ {
		tooMany = append(tooMany, fmt.Sprintf("10.0.0.%d", i))
	}
	var tenEntries, elevenEntries []VolumePoolNfsExportOptions
	for i := 1; i <= MaxVolumePoolIpAclEntries; i++ {
		tenEntries = append(tenEntries, entry(fmt.Sprintf("10.0.1.%d", i)))
	}
	elevenEntries = append(slices.Clone(tenEntries), entry("10.0.1.11"))
	const invalid, failedPrecondition, notFound = "INVALID_ARGUMENT", "FAILED_PRECONDITION", "NOT_FOUND"

	for _, tc := range []struct {
		name string
		// volume is the volume to update, vol-1 if empty, and state is
		// vol-1's state, HOT if empty.
		volume string
		state  string
		acls   []VolumePoolNfsExportOptions
		// wantCode and wantStatus are the expected HTTP code and canonical status
		// of the error, 0 and "" for none.
		wantCode   int
		wantStatus string
	}{
		{name: "nodes and a wider range", acls: []VolumePoolNfsExportOptions{entry("10.128.0.11"), entry("10.128.0.12/32"), entry("192.168.0.0/16")}},
		{name: "single address, /32, and non-network /24 host address", acls: []VolumePoolNfsExportOptions{entry("10.0.0.1"), entry("10.0.0.2/32"), entry("10.0.0.5/24")}},
		{name: "10 entries allowed", acls: tenEntries},
		{name: "no entries", acls: nil},
		{name: "ranges that only overlap", acls: []VolumePoolNfsExportOptions{entry("10.0.0.0/8"), entry("10.0.0.0/16")}},
		{name: "anon IDs with ROOT_SQUASH", acls: []VolumePoolNfsExportOptions{withAnonIDs(entry("10.0.0.0/8"), "ROOT_SQUASH")}},
		{name: "an address twice", acls: []VolumePoolNfsExportOptions{entry("10.128.0.11"), entry("10.128.0.11")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "an address and its /32 range", acls: []VolumePoolNfsExportOptions{entry("10.0.0.1"), entry("10.0.0.1/32")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "a /24 range written with host bits and network bits", acls: []VolumePoolNfsExportOptions{entry("10.0.0.5/24", "10.0.0.0/24")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "a range written two ways", acls: []VolumePoolNfsExportOptions{entry("10.0.0.0/8", "10.0.0.1/8")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "IPv6 address", acls: []VolumePoolNfsExportOptions{entry("fd00::1")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "IPv4-mapped IPv6 address", acls: []VolumePoolNfsExportOptions{entry("::ffff:10.0.0.1")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "IPv4-mapped IPv6 /128 CIDR", acls: []VolumePoolNfsExportOptions{entry("::ffff:10.0.0.1/128")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "IPv4-mapped IPv6 /32 CIDR", acls: []VolumePoolNfsExportOptions{entry("::ffff:10.0.0.1/32")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "not an address", acls: []VolumePoolNfsExportOptions{entry("node-a")}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "11 entries", acls: elevenEntries, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "65 ranges", acls: []VolumePoolNfsExportOptions{entry(tooMany...)}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "entry without IP ranges", acls: []VolumePoolNfsExportOptions{entry("10.128.0.11"), entry()}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "anon IDs without ROOT_SQUASH", acls: []VolumePoolNfsExportOptions{withAnonIDs(entry("10.0.0.0/8"), VolumePoolSquashModeNoRoot)}, wantCode: http.StatusBadRequest, wantStatus: invalid},
		{name: "WARM volume", state: VolumePoolVolumeStateWarm, acls: []VolumePoolNfsExportOptions{entry("10.128.0.11")}, wantCode: http.StatusBadRequest, wantStatus: failedPrecondition},
		{name: "COLD volume", state: VolumePoolVolumeStateCold, acls: []VolumePoolNfsExportOptions{entry("10.128.0.11")}, wantCode: http.StatusBadRequest, wantStatus: failedPrecondition},
		{name: "volume not found", volume: pool + "/volumes/missing", acls: []VolumePoolNfsExportOptions{entry("10.128.0.11")}, wantCode: http.StatusNotFound, wantStatus: notFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, err := NewFakeService()
			if err != nil {
				t.Fatalf("NewFakeService() error = %v", err)
			}
			manager := s.(*fakeServiceManager)
			if _, err := manager.CreateVolumePoolVolume(ctx, pool, "vol-1", 0); err != nil {
				t.Fatalf("CreateVolumePoolVolume() error = %v", err)
			}
			if tc.state != "" {
				manager.allocatedVolumes[name].State = tc.state
			}
			before := copyVolumePoolAcls(manager.allocatedVolumes[name].IpAcls)
			volume := tc.volume
			if volume == "" {
				volume = name
			}

			got, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, volume, tc.acls)
			gotCode, gotStatus := fakeVolumePoolErrorStatus(err)
			if (err != nil) != (tc.wantStatus != "") || gotCode != tc.wantCode || gotStatus != tc.wantStatus {
				t.Fatalf("UpdateVolumePoolVolumeIpAcls() error = %v (HTTP %d, status %q), want HTTP %d status %q", err, gotCode, gotStatus, tc.wantCode, tc.wantStatus)
			}
			stored := manager.allocatedVolumes[name].IpAcls
			if err != nil {
				// A refused update leaves the IP ACLs as they were.
				if diff := cmp.Diff(before, stored); diff != "" {
					t.Errorf("IP ACLs changed although the update was refused (-before +after):\n%s", diff)
				}
				return
			}
			if diff := cmp.Diff(tc.acls, got.IpAcls); diff != "" {
				t.Errorf("returned IP ACLs mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.acls, stored); diff != "" {
				t.Errorf("stored IP ACLs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestFakeVolumePoolVolumeCopies checks that the fake hands out and stores deep
// copies of a volume, so that a test can't change the fake's state through the
// IP ACL slices of a volume that it got or added.
func TestFakeVolumePoolVolumeCopies(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	ctx := context.Background()
	s, err := NewFakeService()
	if err != nil {
		t.Fatalf("NewFakeService() error = %v", err)
	}
	created, err := s.CreateVolumePoolVolume(ctx, pool, "vol-1", 0)
	if err != nil {
		t.Fatalf("CreateVolumePoolVolume() error = %v", err)
	}
	if diff := cmp.Diff(defaultVolumePoolIpAcls(), created.IpAcls); diff != "" {
		t.Fatalf("a new volume's IP ACLs mismatch (-want +got):\n%s", diff)
	}
	created.IpAcls[0].IpRanges[0] = "10.128.0.99"
	got, err := s.GetVolumePoolVolume(ctx, created.Name)
	if err != nil {
		t.Fatalf("GetVolumePoolVolume() error = %v", err)
	}
	got.IpAcls[0].SecurityFlavors[0] = "KRB5"
	again, err := s.GetVolumePoolVolume(ctx, created.Name)
	if err != nil {
		t.Fatalf("GetVolumePoolVolume() error = %v", err)
	}
	if diff := cmp.Diff(defaultVolumePoolIpAcls(), again.IpAcls); diff != "" {
		t.Errorf("changing a returned volume changed the stored one (-want +got):\n%s", diff)
	}

	added := &PoolVolume{Name: pool + "/volumes/vol-2", State: VolumePoolVolumeStateHot, IpAcls: defaultVolumePoolIpAcls()}
	if err := FakeAddVolumePoolVolume(s, added); err != nil {
		t.Fatalf("FakeAddVolumePoolVolume() error = %v", err)
	}
	added.IpAcls[0].IpRanges[0] = "10.128.0.99"
	stored, err := s.GetVolumePoolVolume(ctx, added.Name)
	if err != nil {
		t.Fatalf("GetVolumePoolVolume() error = %v", err)
	}
	if diff := cmp.Diff(defaultVolumePoolIpAcls(), stored.IpAcls); diff != "" {
		t.Errorf("changing an added volume changed the stored one (-want +got):\n%s", diff)
	}
}

// testVolumePoolNodeACL is the IP ACL entry that publishing gives a node, and
// testVolumePoolNodeACLJSON is how requests carry it.
var (
	testVolumePoolNodeACL = VolumePoolNfsExportOptions{
		IpRanges:        []string{"10.128.0.11"},
		AccessMode:      VolumePoolAccessModeReadWrite,
		SquashMode:      VolumePoolSquashModeNoRoot,
		SecurityFlavors: []string{VolumePoolSecurityFlavorAuthSys},
	}
	testVolumePoolNodeACLJSON = `[{"accessMode":"READ_WRITE","ipRanges":["10.128.0.11"],"securityFlavors":["AUTH_SYS"],"squashMode":"NO_ROOT_SQUASH"}]`
)

func TestUpdateVolumePoolVolumeState(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"

	tests := []struct {
		name         string
		state        string
		acls         []VolumePoolNfsExportOptions
		responseCode int
		responseBody string
		wantBodyACLs string // the ipAcls JSON that the request must carry
		want         *PoolVolume
		// wantErr checks the error, which must be nil if wantErr is nil.
		wantErr func(error) bool
	}{
		{
			name:         "makes a WARM volume HOT with the IP ACLs",
			state:        VolumePoolVolumeStateHot,
			acls:         []VolumePoolNfsExportOptions{testVolumePoolNodeACL},
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"}, "state": "HOT", "quotaMib": "1024", "ipAcls": %s}`, name, testVolumePoolNodeACLJSON),
			wantBodyACLs: testVolumePoolNodeACLJSON,
			want:         &PoolVolume{Name: name, IpAddress: "10.0.0.2", MountName: "vol_123", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: []VolumePoolNfsExportOptions{testVolumePoolNodeACL}},
		},
		{
			name:         "moves a HOT volume to WARM with an explicit empty list of IP ACLs",
			state:        VolumePoolVolumeStateWarm,
			acls:         nil,
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "quotaMib": "1024", "state": "WARM"}`, name),
			wantBodyACLs: `[]`,
			want:         &PoolVolume{Name: name, State: VolumePoolVolumeStateWarm, QuotaMib: 1024},
		},
		{
			name:         "IP ACLs on a volume moved to WARM",
			state:        VolumePoolVolumeStateWarm,
			acls:         []VolumePoolNfsExportOptions{testVolumePoolNodeACL},
			responseCode: http.StatusBadRequest,
			responseBody: FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "ip_acls must be empty when moving volume to WARM state").Body,
			wantBodyACLs: testVolumePoolNodeACLJSON,
			wantErr: func(err error) bool {
				return !IsFailedPreconditionErr(err) && status.Code(StatusError(err)) == codes.InvalidArgument
			},
		},
		{
			name:         "freezes the volume with an explicit empty list of IP ACLs",
			state:        VolumePoolVolumeStateCold,
			acls:         nil,
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "quotaMib": "1024", "state": "COLD"}`, name),
			wantBodyACLs: `[]`,
			want:         &PoolVolume{Name: name, State: VolumePoolVolumeStateCold, QuotaMib: 1024},
		},
		{
			name:         "volume is busy",
			state:        VolumePoolVolumeStateCold,
			responseCode: http.StatusBadRequest,
			responseBody: FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "vol-123" cannot be frozen: another operation is in progress on it`).Body,
			wantBodyACLs: `[]`,
			wantErr:      IsFailedPreconditionErr,
		},
		{
			name:         "IP ACLs on a volume to freeze",
			state:        VolumePoolVolumeStateCold,
			acls:         []VolumePoolNfsExportOptions{testVolumePoolNodeACL},
			responseCode: http.StatusBadRequest,
			responseBody: FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "ip_acls must be empty when moving volume to COLD state").Body,
			wantBodyACLs: testVolumePoolNodeACLJSON,
			wantErr: func(err error) bool {
				return !IsFailedPreconditionErr(err) && status.Code(StatusError(err)) == codes.InvalidArgument
			},
		},
		{
			name:         "moves a HOT volume to WARM with an explicit empty slice of IP ACLs",
			state:        VolumePoolVolumeStateWarm,
			acls:         []VolumePoolNfsExportOptions{},
			responseCode: http.StatusOK,
			responseBody: fmt.Sprintf(`{"name": %q, "quotaMib": "1024", "state": "WARM"}`, name),
			wantBodyACLs: `[]`,
			want:         &PoolVolume{Name: name, State: VolumePoolVolumeStateWarm, QuotaMib: 1024},
		},
		{
			name:         "malformed JSON response",
			state:        VolumePoolVolumeStateWarm,
			acls:         nil,
			responseCode: http.StatusOK,
			responseBody: `{not json`,
			wantBodyACLs: `[]`,
			wantErr: func(err error) bool {
				var syntaxErr *json.SyntaxError
				return errors.As(err, &syntaxErr)
			},
		},
		{
			name:         "volume does not exist",
			state:        VolumePoolVolumeStateHot,
			acls:         []VolumePoolNfsExportOptions{testVolumePoolNodeACL},
			responseCode: http.StatusNotFound,
			responseBody: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found").Body,
			wantBodyACLs: testVolumePoolNodeACLJSON,
			wantErr:      IsHTTPNotFoundErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/v1beta1/"+name {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if got := r.URL.Query().Get("updateMask"); got != "state,ipAcls" {
					t.Errorf("updateMask = %q, want state,ipAcls", got)
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("failed to decode request body: %v", err)
				}
				if got := string(body["ipAcls"]); got != tc.wantBodyACLs {
					t.Errorf("request ipAcls = %s, want %s", got, tc.wantBodyACLs)
				}
				if got, want := string(body["state"]), fmt.Sprintf("%q", tc.state); got != want {
					t.Errorf("request state = %s, want %s", got, want)
				}
				if got, want := string(body["name"]), fmt.Sprintf("%q", name); got != want {
					t.Errorf("request name = %s, want %s", got, want)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.responseCode)
				fmt.Fprint(w, tc.responseBody)
			}))
			defer server.Close()
			manager := newVolumePoolTestManager(t, server)

			got, err := manager.UpdateVolumePoolVolumeState(context.Background(), name, tc.state, tc.acls)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("UpdateVolumePoolVolumeState() error = %v, want nil", err)
				}
			} else if err == nil || !tc.wantErr(err) {
				t.Fatalf("UpdateVolumePoolVolumeState() error = %v, want an error that the classifier accepts", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("UpdateVolumePoolVolumeState() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// volumePoolUnfreezeServer answers an unfreeze of the volume name, the polls of
// its operation opName, and the GET of the volume that follows.
type volumePoolUnfreezeServer struct {
	*httptest.Server
	t *testing.T

	mu sync.Mutex
	// unfreezeCode and unfreezeBody answer the unfreeze. opBodies answer the
	// polls of the operation in order, the last one repeating, and opCodes,
	// if set, give the HTTP codes of the polls in order, the last one
	// repeating, 0 for 200.
	unfreezeCode int
	unfreezeBody string
	opCodes      []int
	opBodies     []string
	// truncatePolls is how many polls, from the first, get an HTTP 200 answer
	// whose body is cut short: the connection closes before the body that
	// the headers promise has come.
	truncatePolls int
	// getCode and getBody, if set, override the final GET volume response.
	getCode int
	getBody string
	// requests holds the body of each unfreeze request, and polls and gets
	// count the polls of the operation and the GETs of the volume.
	requests []map[string]json.RawMessage
	polls    int
	gets     int
	// polled, if set, gets a value after each poll.
	polled chan struct{}
}

const (
	testUnfreezeVolume = "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"
	testUnfreezeOp     = "projects/test-project/locations/us-central1/operations/op-1"
)

func newVolumePoolUnfreezeServer(t *testing.T) *volumePoolUnfreezeServer {
	t.Helper()
	s := &volumePoolUnfreezeServer{t: t}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *volumePoolUnfreezeServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1beta1/"+testUnfreezeVolume+":unfreeze":
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Errorf("failed to decode unfreeze request: %v", err)
		}
		s.requests = append(s.requests, body)
		w.WriteHeader(s.unfreezeCode)
		fmt.Fprint(w, s.unfreezeBody)
	case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/"+testUnfreezeOp:
		if s.polls < s.truncatePolls {
			s.polls++
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				s.t.Errorf("failed to take over the connection: %v", err)
				return
			}
			fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"name\": %q, \"do", testUnfreezeOp)
			buf.Flush()
			conn.Close()
			return
		}
		code := 0
		if len(s.opCodes) > 0 {
			code = s.opCodes[min(s.polls, len(s.opCodes)-1)]
		}
		if code != 0 {
			w.WriteHeader(code)
		}
		fmt.Fprint(w, s.opBodies[min(s.polls, len(s.opBodies)-1)])
		s.polls++
		if s.polled != nil {
			// Never block: a wait that goes on polling after the test stops
			// reading must fail the test, not hang it.
			select {
			case s.polled <- struct{}{}:
			default:
			}
		}
	case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/"+testUnfreezeVolume:
		s.gets++
		if s.getCode != 0 {
			w.WriteHeader(s.getCode)
			fmt.Fprint(w, s.getBody)
			return
		}
		fmt.Fprintf(w, `{"name": %q, "mountPoint": {"ipAddress": "10.0.0.7", "mountName": "share_7"}, "quotaMib": "1024", "state": "HOT", "ipAcls": %s}`, testUnfreezeVolume, testVolumePoolNodeACLJSON)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// counts returns how many unfreezes, polls and GETs of the volume the server
// answered.
func (s *volumePoolUnfreezeServer) counts() (unfreezes, polls, gets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests), s.polls, s.gets
}

// cancelOnPollAnswer is an http.RoundTripper that calls cancel once the answer
// to a poll of testUnfreezeOp has arrived, before the client returns it, so
// that the caller's context has ended when the wait sees the answer.
type cancelOnPollAnswer struct {
	http.RoundTripper
	cancel context.CancelFunc
}

func (c cancelOnPollAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.RoundTripper.RoundTrip(req)
	if err == nil && req.URL.Path == "/v1beta1/"+testUnfreezeOp {
		c.cancel()
	}
	return resp, err
}

func TestUnfreezeVolumePoolVolume(t *testing.T) {
	runningOp := fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
	doneOp := fmt.Sprintf(`{"name": %q, "done": true, "response": {"name": %q, "state": "HOT"}}`, testUnfreezeOp, testUnfreezeVolume)
	failedOp := func(code int, message, details string) string {
		return fmt.Sprintf(`{"name": %q, "done": true, "error": {"code": %d, "message": %q, "details": %s}}`, testUnfreezeOp, code, message, details)
	}
	noFreeShareDetails := `[{"@type": "type.googleapis.com/google.rpc.PreconditionFailure", "violations": [{"type": "insufficient_pool_capacity", "subject": "volume-pool", "description": "no free share"}]}]`
	unfrozen := &PoolVolume{Name: testUnfreezeVolume, IpAddress: "10.0.0.7", MountName: "share_7", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: []VolumePoolNfsExportOptions{testVolumePoolNodeACL}}

	tests := []struct {
		name          string
		unfreezeCode  int
		unfreezeBody  string
		opCodes       []int
		opBodies      []string
		truncatePolls int
		getCode       int
		getBody       string
		timeout       time.Duration // the manager's poll timeout, if set
		// cancelOnPoll is whether the caller's context ends as soon as the
		// answer to the first poll arrives.
		cancelOnPoll bool
		want         *PoolVolume
		// wantErr checks the error, which must be nil if wantErr is nil.
		wantErr func(error) bool
		// wantPolls is how many times the operation is polled, or, if
		// minPolls is set, the operation is polled at least minPolls times.
		wantPolls int
		minPolls  int
		wantGets  int
	}{
		{
			name:         "waits for the unfreeze, then reads the volume",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{runningOp, doneOp},
			want:         unfrozen,
			wantPolls:    2,
			wantGets:     1,
		},
		{
			name:         "an operation that is done at once isn't polled",
			unfreezeCode: http.StatusOK,
			unfreezeBody: doneOp,
			want:         unfrozen,
			wantGets:     1,
		},
		{
			// The failed operation's code survives, without a poll or a read.
			name:         "an operation that has failed at once isn't polled",
			unfreezeCode: http.StatusOK,
			unfreezeBody: failedOp(9, "the volume's backup is missing", "[]"),
			wantErr: func(err error) bool {
				return status.Code(err) == codes.FailedPrecondition && strings.Contains(err.Error(), "the volume's backup is missing")
			},
		},
		{
			name:         "another operation holds the volume",
			unfreezeCode: http.StatusBadRequest,
			unfreezeBody: FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "vol-123" has an ongoing operation`).Body,
			wantErr:      IsFailedPreconditionErr,
		},
		{
			name:         "volume is not COLD",
			unfreezeCode: http.StatusBadRequest,
			unfreezeBody: FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "vol-123" is not in COLD state (current state: HOT)`).Body,
			wantErr:      IsFailedPreconditionErr,
		},
		{
			name:         "volume does not exist",
			unfreezeCode: http.StatusNotFound,
			unfreezeBody: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", `volume "vol-123" not found`).Body,
			wantErr:      IsHTTPNotFoundErr,
		},
		{
			// The operation's code and details survive, so that the driver
			// can tell this failure from others.
			name:         "the operation fails: no free share in the volume pool",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{failedOp(9, "the volume pool has no available capacity to unfreeze this volume", noFreeShareDetails)},
			wantErr: func(err error) bool {
				st, ok := status.FromError(err)
				return ok && st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), "insufficient_pool_capacity") && strings.Contains(st.Message(), "no available capacity")
			},
			wantPolls: 1,
		},
		{
			name:         "the operation fails with another code",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{failedOp(13, "backend error", "[]")},
			wantErr: func(err error) bool {
				return status.Code(err) == codes.Internal && strings.Contains(err.Error(), "backend error")
			},
			wantPolls: 1,
		},
		{
			// A failed operation must not look like a success.
			name:         "the operation fails without a code",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{failedOp(0, "unknown failure", "[]")},
			wantErr:      func(err error) bool { return status.Code(err) == codes.Unknown },
			wantPolls:    1,
		},
		{
			name:         "the operation is still running when the wait times out",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{runningOp},
			timeout:      150 * time.Millisecond,
			wantErr: func(err error) bool {
				return status.Code(err) == codes.DeadlineExceeded && strings.Contains(err.Error(), testUnfreezeOp)
			},
			minPolls: 1,
		},
		{
			// The API still unfreezes the volume, so a poll error that can
			// clear by itself doesn't end the wait, which holds the volume's
			// lock in the driver.
			name:         "a poll of the operation gets HTTP 503, and the next one finds it done",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusServiceUnavailable, 0},
			opBodies:     []string{FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable").Body, doneOp},
			want:         unfrozen,
			wantPolls:    2,
			wantGets:     1,
		},
		{
			name:         "a poll of the operation gets HTTP 409 ABORTED, and the next one finds it done",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusConflict, 0},
			opBodies:     []string{FakeVolumePoolError(http.StatusConflict, "ABORTED", "concurrency contention, please retry").Body, doneOp},
			want:         unfrozen,
			wantPolls:    2,
			wantGets:     1,
		},
		{
			name:         "a poll of the operation gets HTTP 429, and the next one finds it done",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusTooManyRequests, 0},
			opBodies:     []string{FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "Quota exceeded for quota metric 'Read requests'").Body, doneOp},
			want:         unfrozen,
			wantPolls:    2,
			wantGets:     1,
		},
		{
			// The answer can't be read, but the operation still runs.
			name:          "a poll's answer is cut short, and the next one finds it done",
			unfreezeCode:  http.StatusOK,
			unfreezeBody:  runningOp,
			truncatePolls: 1,
			opBodies:      []string{doneOp},
			want:          unfrozen,
			wantPolls:     2,
			wantGets:      1,
		},
		{
			name:         "a poll's answer can't be decoded, and the next one finds it done",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{"not an operation", doneOp},
			want:         unfrozen,
			wantPolls:    2,
			wantGets:     1,
		},
		{
			name:         "polls of the operation get HTTP 503 until the wait times out",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusServiceUnavailable},
			opBodies:     []string{FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable").Body},
			timeout:      150 * time.Millisecond,
			wantErr: func(err error) bool {
				return status.Code(err) == codes.DeadlineExceeded && strings.Contains(err.Error(), testUnfreezeOp)
			},
			minPolls: 1,
		},
		{
			// Canceled gRPC status error, not the poll's: the caller gave up.
			name:         "the caller's context ends when a poll of the operation gets HTTP 503",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusServiceUnavailable},
			opBodies:     []string{FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable").Body},
			cancelOnPoll: true,
			wantErr: func(err error) bool {
				var googleErr *googleapi.Error
				return status.Code(err) == codes.Canceled && !errors.As(err, &googleErr)
			},
			wantPolls: 1,
		},
		{
			// An error that doesn't clear by itself ends the wait at once.
			name:         "a poll of the operation gets HTTP 403",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusForbidden},
			opBodies:     []string{FakeVolumePoolError(http.StatusForbidden, "PERMISSION_DENIED", "Permission denied on the operation").Body},
			wantErr: func(err error) bool {
				var googleErr *googleapi.Error
				return errors.As(err, &googleErr) && googleErr.Code == http.StatusForbidden
			},
			wantPolls: 1,
		},
		{
			// The volume exists, and the unfreeze may have ended or may still
			// run: Aborted, never the googleapi 404, which becomes NotFound.
			name:         "a poll of the operation gets HTTP 404",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opCodes:      []int{http.StatusNotFound},
			opBodies:     []string{FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "Operation not found").Body},
			wantErr: func(err error) bool {
				return status.Code(err) == codes.Aborted && !IsHTTPNotFoundErr(err) && status.Code(StatusError(err)) == codes.Aborted &&
					strings.Contains(err.Error(), testUnfreezeOp) && strings.Contains(err.Error(), "was not found while waiting")
			},
			wantPolls: 1,
		},
		{
			name:         "the unfreeze response has no operation",
			unfreezeCode: http.StatusOK,
			unfreezeBody: `{}`,
			wantErr:      func(err error) bool { return err != nil && strings.Contains(err.Error(), "no operation name") },
		},
		{
			name:         "malformed JSON in unfreeze response",
			unfreezeCode: http.StatusOK,
			unfreezeBody: `{not json`,
			wantErr: func(err error) bool {
				var syntaxErr *json.SyntaxError
				return errors.As(err, &syntaxErr)
			},
		},
		{
			name:         "final GetVolumePoolVolume fails after operation succeeds",
			unfreezeCode: http.StatusOK,
			unfreezeBody: runningOp,
			opBodies:     []string{doneOp},
			getCode:      http.StatusServiceUnavailable,
			getBody:      FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "service unavailable").Body,
			wantPolls:    1,
			wantGets:     1,
			wantErr: func(err error) bool {
				var gErr *googleapi.Error
				return errors.As(err, &gErr) && gErr.Code == http.StatusServiceUnavailable
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newVolumePoolUnfreezeServer(t)
			srv.unfreezeCode, srv.unfreezeBody, srv.opCodes, srv.opBodies, srv.truncatePolls, srv.getCode, srv.getBody = tc.unfreezeCode, tc.unfreezeBody, tc.opCodes, tc.opBodies, tc.truncatePolls, tc.getCode, tc.getBody
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			manager := newVolumePoolTestManager(t, srv.Server)
			if tc.cancelOnPoll {
				manager = newVolumePoolTestManagerWithClient(t, srv.Server, &http.Client{Transport: cancelOnPollAnswer{srv.Client().Transport, cancel}})
			}
			if tc.timeout != 0 {
				manager.volumePoolPoll.timeout = tc.timeout
			}

			got, err := manager.UnfreezeVolumePoolVolume(ctx, testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want nil", err)
				}
			} else if err == nil || !tc.wantErr(err) {
				t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want an error that the classifier accepts", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("UnfreezeVolumePoolVolume() mismatch (-want +got):\n%s", diff)
			}
			unfreezes, polls, gets := srv.counts()
			if tc.minPolls > 0 {
				if polls < tc.minPolls {
					t.Errorf("operation polled %d times, want at least %d", polls, tc.minPolls)
				}
			} else if polls != tc.wantPolls {
				t.Errorf("operation polled %d times, want %d", polls, tc.wantPolls)
			}
			if gets != tc.wantGets {
				t.Errorf("volume read %d times, want %d", gets, tc.wantGets)
			}
			if unfreezes != 1 {
				t.Fatalf("got %d unfreeze requests, want 1", unfreezes)
			}
			body := srv.requests[0]
			if got := string(body["ipAcls"]); got != testVolumePoolNodeACLJSON {
				t.Errorf("request ipAcls = %s, want %s", got, testVolumePoolNodeACLJSON)
			}
			if keys := slices.Sorted(maps.Keys(body)); !slices.Equal(keys, []string{"ipAcls", "requestId"}) {
				t.Errorf("request body has %v, want only ipAcls and requestId: no quota, so that the volume keeps its quota", keys)
			}
			var id string
			if err := json.Unmarshal(body["requestId"], &id); err != nil || uuid.Validate(id) != nil {
				t.Errorf("requestId = %s, want a UUID", body["requestId"])
			}
		})
	}
}

// dialTimeoutError is the error of a dial or a DNS lookup that times out, as
// the net package makes it: a timeout that matches context.DeadlineExceeded.
type dialTimeoutError struct{}

func (dialTimeoutError) Error() string   { return "i/o timeout" }
func (dialTimeoutError) Timeout() bool   { return true }
func (dialTimeoutError) Temporary() bool { return true }
func (dialTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// TestIsTransientVolumePoolPollError checks which poll errors end the wait for a
// Volume Pool operation: HTTP 4xx answers other than 429 and 409 ABORTED,
// failed operations, errors that a cancel caused, and the bare
// context.DeadlineExceeded of the wait's or the caller's deadline. Every other
// poll error is polled through, including dial and DNS timeouts, which match
// context.DeadlineExceeded inside a *url.Error, HTTP/2 stream errors, and
// answers whose body fails while it is read or decoded.
func TestIsTransientVolumePoolPollError(t *testing.T) {
	pollURL := "https://file.googleapis.com/v1beta1/" + testUnfreezeOp
	reset := &url.Error{Op: "Get", URL: pollURL, Err: errors.New("read: connection reset by peer")}
	dialTimeout := &url.Error{Op: "Get", URL: pollURL, Err: &net.OpError{Op: "dial", Net: "tcp", Err: dialTimeoutError{}}}
	dnsTimeout := &url.Error{Op: "Get", URL: pollURL, Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "i/o timeout", Name: "file.googleapis.com", IsTimeout: true, UnwrapErr: context.DeadlineExceeded}}}
	for _, err := range []error{dialTimeout, dnsTimeout} {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%v doesn't match context.DeadlineExceeded, as the net package's timeouts do", err)
		}
	}
	var undecodable map[string]any
	decodeErr := json.Unmarshal([]byte("not an operation"), &undecodable)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "no error"},
		{name: "HTTP 500", err: FakeVolumePoolError(http.StatusInternalServerError, "INTERNAL", "Internal error"), want: true},
		{name: "HTTP 503", err: FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable"), want: true},
		{name: "HTTP 408", err: FakeVolumePoolError(http.StatusRequestTimeout, "DEADLINE_EXCEEDED", "Request timeout"), want: true},
		{name: "HTTP 429", err: FakeVolumePoolError(http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "Quota exceeded"), want: true},
		{name: "HTTP 409 ABORTED", err: FakeVolumePoolError(http.StatusConflict, "ABORTED", "concurrency contention, please retry"), want: true},
		{name: "HTTP 409 ALREADY_EXISTS", err: FakeVolumePoolError(http.StatusConflict, "ALREADY_EXISTS", "Operation already exists")},
		{name: "HTTP 400", err: FakeVolumePoolError(http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid operation name")},
		{name: "HTTP 401", err: FakeVolumePoolError(http.StatusUnauthorized, "UNAUTHENTICATED", "Request had invalid authentication credentials")},
		{name: "HTTP 403", err: FakeVolumePoolError(http.StatusForbidden, "PERMISSION_DENIED", "Permission denied on the operation")},
		{name: "HTTP 404", err: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "Operation not found")},
		{name: "a request that failed in transport", err: reset, want: true},
		{name: "a wrapped request that failed in transport", err: fmt.Errorf("poll: %w", reset), want: true},
		{name: "a request whose dial timed out", err: dialTimeout, want: true},
		{name: "a request whose DNS lookup timed out", err: dnsTimeout, want: true},
		// gensupport returns the bare context error for a request whose
		// context has ended, so the wait's deadline and a cancel come as the
		// bare context errors of the last rows. A *url.Error that matches
		// context.DeadlineExceeded is a request's own timeout, such as a dial's.
		{name: "a request whose own timeout matches context.DeadlineExceeded", err: &url.Error{Op: "Get", URL: pollURL, Err: context.DeadlineExceeded}, want: true},
		{name: "a token that couldn't be fetched", err: &url.Error{Op: "Get", URL: pollURL, Err: errors.New("oauth2: cannot fetch token: 400 Bad Request")}, want: true},
		{name: "a request that the caller's context canceled", err: &url.Error{Op: "Get", URL: pollURL, Err: context.Canceled}},
		{name: "an answer cut short", err: io.ErrUnexpectedEOF, want: true},
		{name: "an answer whose connection was reset while it was read", err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}, want: true},
		{name: "an answer whose HTTP/2 stream was reset", err: errors.New("stream error: stream ID 3; INTERNAL_ERROR; received from peer"), want: true},
		{name: "an answer cut short by an HTTP/2 GOAWAY", err: errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR, debug=""`), want: true},
		{name: "an answer that the caller's cancel cut short", err: &net.OpError{Op: "read", Net: "tcp", Err: context.Canceled}},
		{name: "an answer that can't be decoded", err: decodeErr, want: true},
		{name: "another error", err: errors.New("failed to decode the operation"), want: true},
		{name: "a failed operation", err: status.Error(codes.FailedPrecondition, "operation op-1 failed: the volume's backup is missing")},
		{name: "the wait's deadline", err: fmt.Errorf("timed out waiting for operation %s: %w", testUnfreezeOp, context.DeadlineExceeded)},
		{name: "the caller's deadline", err: context.DeadlineExceeded},
		{name: "the caller's cancel", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientVolumePoolPollError(tc.err); got != tc.want {
				t.Errorf("isTransientVolumePoolPollError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestFakeBindVolumePoolShare checks that every share that the fake binds a
// volume to has a mount name and a valid IP address that no earlier share had,
// also past 254 binds, and that the first binds keep the addresses that tests
// expect.
func TestFakeBindVolumePoolShare(t *testing.T) {
	manager := &fakeServiceManager{}
	wantIPs := map[int]string{1: "10.1.2.2", 253: "10.1.2.254", 254: "10.1.3.1", 508: "10.1.4.1"}
	ips, names := map[string]int{}, map[string]int{}
	for n := 1; n <= 600; n++ {
		vol := &PoolVolume{}
		manager.volumePoolMu.Lock()
		manager.bindVolumePoolShare(vol)
		manager.volumePoolMu.Unlock()
		if want, ok := wantIPs[n]; ok && vol.IpAddress != want {
			t.Errorf("bind %d got IP address %s, want %s", n, vol.IpAddress, want)
		}
		if net.ParseIP(vol.IpAddress) == nil {
			t.Fatalf("bind %d got IP address %q, which isn't valid", n, vol.IpAddress)
		}
		if earlier, ok := ips[vol.IpAddress]; ok {
			t.Fatalf("bind %d got IP address %s, which bind %d got", n, vol.IpAddress, earlier)
		}
		if earlier, ok := names[vol.MountName]; ok {
			t.Fatalf("bind %d got mount name %s, which bind %d got", n, vol.MountName, earlier)
		}
		ips[vol.IpAddress], names[vol.MountName] = n, n
	}
}

// TestUnfreezeVolumePoolVolume_ContextCanceled checks that the wait for an
// unfreeze ends with the context's error when the caller's context ends.
func TestUnfreezeVolumePoolVolume_ContextCanceled(t *testing.T) {
	srv := newVolumePoolUnfreezeServer(t)
	runningOp := fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
	srv.unfreezeCode, srv.unfreezeBody, srv.opBodies = http.StatusOK, runningOp, []string{runningOp}
	srv.polled = make(chan struct{}, 100)
	manager := newVolumePoolTestManager(t, srv.Server)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-srv.polled
		cancel()
	}()

	_, err := manager.UnfreezeVolumePoolVolume(ctx, testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
	if got := status.Code(err); got != codes.Canceled {
		t.Fatalf("UnfreezeVolumePoolVolume() error = %v (code %v), want Canceled", err, got)
	}
	if got := status.Code(StatusError(err)); got != codes.Canceled {
		t.Errorf("StatusError code = %v, want %v", got, codes.Canceled)
	}
}

// TestUnfreezeVolumePoolVolume_RefusesEmptyIpAcls checks that the real client
// and the fake refuse to unfreeze a volume without IP ACLs, with the same gRPC
// InvalidArgument status error, before any request or change, whether the
// volume exists or not: the API is expected to give the volume the IP ACLs of
// the share that it restores the volume onto.
func TestUnfreezeVolumePoolVolume_RefusesEmptyIpAcls(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		acls []VolumePoolNfsExportOptions
	}{
		{name: "nil IP ACLs"},
		{name: "empty IP ACLs", acls: []VolumePoolNfsExportOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newVolumePoolUnfreezeServer(t)
			vol, realErr := newVolumePoolTestManager(t, srv.Server).UnfreezeVolumePoolVolume(ctx, name, tc.acls)
			if vol != nil || status.Code(realErr) != codes.InvalidArgument {
				t.Errorf("real client: UnfreezeVolumePoolVolume() = %+v, %v; want nil, InvalidArgument", vol, realErr)
			}
			if unfreezes, polls, gets := srv.counts(); unfreezes+polls+gets != 0 {
				t.Errorf("real client sent %d unfreezes, %d polls and %d GETs, want no request", unfreezes, polls, gets)
			}

			fake := newFakeVolumePoolVolume(t, pool, VolumePoolVolumeStateCold)
			before := copyPoolVolume(fake.allocatedVolumes[name])
			vol, fakeErr := fake.UnfreezeVolumePoolVolume(ctx, name, tc.acls)
			if vol != nil || fakeErr == nil || realErr == nil || fakeErr.Error() != realErr.Error() {
				t.Errorf("fake: UnfreezeVolumePoolVolume() = %+v, %v; want nil and the real client's error %v", vol, fakeErr, realErr)
			}
			if diff := cmp.Diff(before, fake.allocatedVolumes[name]); diff != "" {
				t.Errorf("fake: volume changed although the unfreeze was refused (-before +after):\n%s", diff)
			}
			if _, err := fake.UnfreezeVolumePoolVolume(ctx, pool+"/volumes/missing", tc.acls); status.Code(err) != codes.InvalidArgument {
				t.Errorf("fake: UnfreezeVolumePoolVolume() of a missing volume = %v, want InvalidArgument before the lookup", err)
			}
		})
	}
}

func TestUnfreezeVolumePoolVolume_NewRequestIDPerCall(t *testing.T) {
	srv := newVolumePoolUnfreezeServer(t)
	srv.unfreezeCode = http.StatusBadRequest
	srv.unfreezeBody = FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "vol-123" has an ongoing operation`).Body
	manager := newVolumePoolTestManager(t, srv.Server)

	for i := 0; i < 2; i++ {
		if _, err := manager.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); !IsFailedPreconditionErr(err) {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want HTTP 400 FAILED_PRECONDITION", err)
		}
	}
	var ids []string
	for _, body := range srv.requests {
		var id string
		if err := json.Unmarshal(body["requestId"], &id); err != nil {
			t.Fatalf("failed to decode requestId %s: %v", body["requestId"], err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] == ids[1] {
		t.Errorf("request IDs = %q, want two different IDs", ids)
	}
}

// TestIsVolumePoolOpDone_CodeBounds checks that isVolumePoolOpDone keeps valid
// gRPC status codes (1..16) and clamps negative, zero, and out-of-range codes
// to codes.Unknown.
func TestIsVolumePoolOpDone_CodeBounds(t *testing.T) {
	for _, tc := range []struct {
		code int64
		want codes.Code
	}{
		{code: -1, want: codes.Unknown},
		{code: 0, want: codes.Unknown},
		{code: 1, want: codes.Canceled},
		{code: 9, want: codes.FailedPrecondition},
		{code: 16, want: codes.Unauthenticated},
		{code: 17, want: codes.Unknown},
		{code: 400, want: codes.Unknown},
		{code: 500, want: codes.Unknown},
	} {
		t.Run(fmt.Sprintf("code=%d", tc.code), func(t *testing.T) {
			done, err := isVolumePoolOpDone(&filev1beta1.Operation{
				Name:  testUnfreezeOp,
				Done:  true,
				Error: &filev1beta1.Status{Code: tc.code, Message: "boom"},
			})
			if !done {
				t.Fatalf("isVolumePoolOpDone() done = false, want true")
			}
			if got := status.Code(err); got != tc.want {
				t.Errorf("isVolumePoolOpDone() code = %v, want %v (err: %v)", got, tc.want, err)
			}
		})
	}
}

// expiringPollContext is a context whose deadline passes when expire is called,
// so tests can trigger outer context.DeadlineExceeded deterministically from a
// RoundTripper or HTTP handler without wall-clock sleeps.
type expiringPollContext struct {
	context.Context
	done chan struct{}
}

func newExpiringPollContext() (*expiringPollContext, func()) {
	c := &expiringPollContext{Context: context.Background(), done: make(chan struct{})}
	var once sync.Once
	return c, func() { once.Do(func() { close(c.done) }) }
}

func (c *expiringPollContext) Done() <-chan struct{} { return c.done }

func (c *expiringPollContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// TestWaitForVolumePoolOp_TimeoutPreservesLastPollError checks operation poll
// retries, timeout error preservation, and per-request timeouts on
// UnfreezeVolumePoolVolume.
func TestWaitForVolumePoolOp_TimeoutPreservesLastPollError(t *testing.T) {
	t.Run("repeated dial timeouts", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		dialer := &net.Dialer{}
		var pollDials int
		var mu sync.Mutex
		client := &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				mu.Lock()
				pollDials++
				n := pollDials
				mu.Unlock()
				if n > 1 {
					return nil, &net.OpError{Op: "dial", Net: network, Err: dialTimeoutError{}}
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}}
		svc, err := newGCFSService("test", client, srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 150 * time.Millisecond}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if status.Code(err) != codes.DeadlineExceeded || !strings.Contains(err.Error(), "whose last poll failed") || !strings.Contains(err.Error(), "i/o timeout") {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want DeadlineExceeded preserving dial timeout", err)
		}
	})

	t.Run("dial timeout on poll retries to success", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		srv.opBodies = []string{fmt.Sprintf(`{"name": %q, "done": true}`, testUnfreezeOp)}
		dialer := &net.Dialer{}
		var dials, dialFailures int
		var mu sync.Mutex
		client := &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				mu.Lock()
				dials++
				n := dials
				if n == 2 {
					dialFailures++
					mu.Unlock()
					return nil, &net.OpError{Op: "dial", Net: network, Err: dialTimeoutError{}}
				}
				mu.Unlock()
				return dialer.DialContext(ctx, network, addr)
			},
		}}
		svc, err := newGCFSService("test", client, srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 2 * time.Second}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		vol, err := svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want nil after dial timeout retry", err)
		}
		if vol == nil || vol.State != VolumePoolVolumeStateHot {
			t.Errorf("UnfreezeVolumePoolVolume() = %+v, want HOT volume", vol)
		}
		mu.Lock()
		gotFailures := dialFailures
		mu.Unlock()
		if gotFailures != 1 {
			t.Errorf("dial failures = %d, want 1", gotFailures)
		}
	})

	t.Run("dropped connection on poll retries to success", func(t *testing.T) {
		var polls int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze"):
				fmt.Fprintf(w, `{"name": %q, "done": false}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeOp):
				mu.Lock()
				polls++
				n := polls
				mu.Unlock()
				if n == 1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Errorf("Hijack(): %v", err)
						return
					}
					conn.Close()
					return
				}
				fmt.Fprintf(w, `{"name": %q, "done": true}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeVolume):
				fmt.Fprintf(w, `{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.1.2.8", "mountName": "share_8"}, "ipAcls": %s}`, testUnfreezeVolume, testVolumePoolNodeACLJSON)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// Disable keep-alives so Go's HTTP client does not silently retry a
		// closed reused connection before returning the transport error.
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		svc, err := newGCFSService("test", client, srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 2 * time.Second}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		vol, err := svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want nil after dropped connection retry", err)
		}
		if vol == nil || vol.State != VolumePoolVolumeStateHot || vol.IpAddress != "10.1.2.8" {
			t.Errorf("UnfreezeVolumePoolVolume() = %+v, want HOT volume at 10.1.2.8", vol)
		}
		mu.Lock()
		gotPolls := polls
		mu.Unlock()
		if gotPolls != 2 {
			t.Errorf("operation polled %d times, want 2", gotPolls)
		}
	})

	t.Run("transient 503 followed by wait timeout preserves last poll error", func(t *testing.T) {
		var polls int
		var mu sync.Mutex
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze"):
				fmt.Fprintf(w, `{"name": %q, "done": false}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeOp):
				mu.Lock()
				polls++
				n := polls
				mu.Unlock()
				if n == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "service unavailable").Body)
					return
				}
				// Hold poll 2 until the wait timeout expires so poll 1's 503
				// remains the last poll error when waitForVolumePoolOp stops.
				select {
				case <-r.Context().Done():
				case <-release:
				}
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		defer close(release)

		svc, err := newGCFSService("test", srv.Client(), srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{
			interval:       time.Millisecond,
			timeout:        150 * time.Millisecond,
			requestTimeout: 2 * time.Second,
		}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if status.Code(err) != codes.DeadlineExceeded || !strings.Contains(err.Error(), "whose last poll failed") || !strings.Contains(err.Error(), "503") {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want DeadlineExceeded preserving 503", err)
		}
	})

	t.Run("outer ctx deadline expires after transient poll error preserves op name and last poll error", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		srv.opCodes = []int{http.StatusServiceUnavailable}
		srv.opBodies = []string{FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "backend overloaded").Body}

		ctx, expire := newExpiringPollContext()
		// Expire the outer context deterministically as soon as poll 1's 503
		// response arrives (no wall-clock race between poll interval and timeout).
		client := &http.Client{Transport: cancelOnPollAnswer{srv.Client().Transport, expire}}
		svc, err := newGCFSService("test", client, srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(ctx, testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if status.Code(err) != codes.DeadlineExceeded ||
			!strings.Contains(err.Error(), testUnfreezeOp) ||
			!strings.Contains(err.Error(), "whose last poll failed") ||
			!strings.Contains(err.Error(), "503") {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want DeadlineExceeded preserving op name and 503", err)
		}
		if _, polls, _ := srv.counts(); polls != 1 {
			t.Errorf("operation polled %d times, want 1", polls)
		}
	})

	t.Run("outer ctx deadline expires while operation is still running omits last poll error", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		runningOp := fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = runningOp
		srv.opBodies = []string{runningOp}

		ctx, expire := newExpiringPollContext()
		client := &http.Client{Transport: cancelOnPollAnswer{srv.Client().Transport, expire}}
		svc, err := newGCFSService("test", client, srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(ctx, testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if status.Code(err) != codes.DeadlineExceeded ||
			!strings.Contains(err.Error(), testUnfreezeOp) ||
			strings.Contains(err.Error(), "whose last poll failed") {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want DeadlineExceeded with op name and without last poll error", err)
		}
		if _, polls, _ := srv.counts(); polls != 1 {
			t.Errorf("operation polled %d times, want 1", polls)
		}
	})

	t.Run("hung poll exceeds per-poll requestTimeout and retries to success", func(t *testing.T) {
		var polls int
		var mu sync.Mutex
		releaseHung := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze"):
				fmt.Fprintf(w, `{"name": %q, "done": false}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeOp):
				mu.Lock()
				polls++
				n := polls
				mu.Unlock()
				if n == 1 {
					select {
					case <-r.Context().Done():
					case <-releaseHung:
					}
					return
				}
				fmt.Fprintf(w, `{"name": %q, "done": true}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeVolume):
				fmt.Fprintf(w, `{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.1.2.9", "mountName": "share_9"}, "ipAcls": %s}`, testUnfreezeVolume, testVolumePoolNodeACLJSON)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		defer close(releaseHung)

		svc, err := newGCFSService("test", srv.Client(), srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{
			interval:       time.Millisecond,
			timeout:        2 * time.Second,
			requestTimeout: 150 * time.Millisecond,
		}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		vol, err := svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want nil after retrying hung poll", err)
		}
		if vol == nil || vol.State != VolumePoolVolumeStateHot || vol.IpAddress != "10.1.2.9" {
			t.Errorf("UnfreezeVolumePoolVolume() = %+v, want HOT volume at 10.1.2.9", vol)
		}
		mu.Lock()
		gotPolls := polls
		mu.Unlock()
		if gotPolls != 2 {
			t.Errorf("operation polled %d times, want 2 (1 hung + 1 success)", gotPolls)
		}
	})

	t.Run("hung POST :unfreeze exceeds requestTimeout", func(t *testing.T) {
		releaseHung := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-releaseHung:
			}
		}))
		defer srv.Close()
		defer close(releaseHung)

		svc, err := newGCFSService("test", srv.Client(), srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{
			interval:       time.Millisecond,
			timeout:        2 * time.Second,
			requestTimeout: 150 * time.Millisecond,
		}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want context.DeadlineExceeded", err)
		}
		if got := status.Code(StatusError(err)); got != codes.DeadlineExceeded {
			t.Errorf("StatusError code = %v, want DeadlineExceeded", got)
		}
	})

	t.Run("hung final GetVolumePoolVolume exceeds requestTimeout", func(t *testing.T) {
		var unfreezes, gets atomic.Int32
		releaseHung := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze"):
				unfreezes.Add(1)
				fmt.Fprintf(w, `{"name": %q, "done": true}`, testUnfreezeOp)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+testUnfreezeVolume):
				gets.Add(1)
				select {
				case <-r.Context().Done():
				case <-releaseHung:
				}
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		defer close(releaseHung)

		svc, err := newGCFSService("test", srv.Client(), srv.URL+"/", "", withVolumePoolPollOpts(volumePoolPollOpts{
			interval:       time.Millisecond,
			timeout:        2 * time.Second,
			requestTimeout: 150 * time.Millisecond,
		}))
		if err != nil {
			t.Fatalf("newGCFSService() error = %v", err)
		}
		_, err = svc.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want context.DeadlineExceeded", err)
		}
		if got := status.Code(StatusError(err)); got != codes.DeadlineExceeded {
			t.Errorf("StatusError code = %v, want DeadlineExceeded", got)
		}
		if got := unfreezes.Load(); got != 1 {
			t.Errorf("POST :unfreeze called %d times, want 1", got)
		}
		if got := gets.Load(); got != 1 {
			t.Errorf("final GetVolumePoolVolume called %d times, want 1", got)
		}
	})

	t.Run("non-positive volumePoolPollOpts fall back to defaults", func(t *testing.T) {
		mgr := &gcfsServiceManager{volumePoolPoll: volumePoolPollOpts{interval: -time.Second, timeout: -time.Minute, requestTimeout: -time.Second}}
		opts := mgr.resolveVolumePoolPollOpts()
		if opts.interval != volumePoolOpPollInterval || opts.timeout != volumePoolOpTimeout || opts.requestTimeout != volumePoolOpRequestTimeout {
			t.Errorf("resolveVolumePoolPollOpts() = %+v, want defaults (%v, %v, %v)", opts, volumePoolOpPollInterval, volumePoolOpTimeout, volumePoolOpRequestTimeout)
		}
	})
}

// newFakeVolumePoolVolume returns a fake file service with the volume
// pool/volumes/vol-1, created HOT and then put in state. A volume that isn't
// HOT has no mount point and no IP ACLs, as the API reports it.
func newFakeVolumePoolVolume(t *testing.T, pool, state string) *fakeServiceManager {
	t.Helper()
	s, err := NewFakeService()
	if err != nil {
		t.Fatalf("NewFakeService() error = %v", err)
	}
	manager := s.(*fakeServiceManager)
	vol, err := manager.CreateVolumePoolVolume(context.Background(), pool, "vol-1", 0)
	if err != nil {
		t.Fatalf("CreateVolumePoolVolume() error = %v", err)
	}
	if state != VolumePoolVolumeStateHot {
		stored := manager.allocatedVolumes[vol.Name]
		stored.State = state
		stored.IpAddress, stored.MountName, stored.IpAcls = "", "", nil
	}
	return manager
}

// The fake changes volume states like the API does, and fails with the API's
// HTTP errors, so that tests can't move a volume in a way that the API would
// refuse.
func TestFakeUpdateVolumePoolVolumeState(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	nodeACLs := []VolumePoolNfsExportOptions{testVolumePoolNodeACL}
	const invalid, failedPrecondition, notFound = "INVALID_ARGUMENT", "FAILED_PRECONDITION", "NOT_FOUND"

	for _, tc := range []struct {
		name   string
		from   string // vol-1's state before the update
		busy   bool   // whether another operation holds vol-1
		volume string // the volume to update, vol-1 if empty
		state  string
		acls   []VolumePoolNfsExportOptions
		// want is vol-1 after the update. A refused update leaves it as it
		// was.
		want *PoolVolume
		// wantStatus is the canonical status of the error, "" for none, and
		// wantMessage a part of its message.
		wantStatus  string
		wantMessage string
	}{
		{
			name: "WARM to HOT binds a share and sets the IP ACLs",
			from: VolumePoolVolumeStateWarm, state: VolumePoolVolumeStateHot, acls: nodeACLs,
			want: &PoolVolume{Name: name, IpAddress: "10.1.2.2", MountName: "share_1", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: nodeACLs},
		},
		{
			name: "HOT to HOT keeps the mount point",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateHot, acls: nodeACLs,
			want: &PoolVolume{Name: name, IpAddress: "10.1.1.1", MountName: "vol_vol-1", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: nodeACLs},
		},
		{
			name: "HOT to COLD clears the mount point and the IP ACLs",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateCold,
			want: &PoolVolume{Name: name, State: VolumePoolVolumeStateCold, QuotaMib: 1024},
		},
		{
			name: "WARM to COLD",
			from: VolumePoolVolumeStateWarm, state: VolumePoolVolumeStateCold,
			want: &PoolVolume{Name: name, State: VolumePoolVolumeStateCold, QuotaMib: 1024},
		},
		{
			name: "HOT to WARM",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateWarm,
			want: &PoolVolume{Name: name, State: VolumePoolVolumeStateWarm, QuotaMib: 1024},
		},
		{
			name: "a COLD volume can only be unfrozen",
			from: VolumePoolVolumeStateCold, state: VolumePoolVolumeStateHot, acls: nodeACLs,
			wantStatus: failedPrecondition,
		},
		{
			name: "a volume being created can't change state",
			from: VolumePoolVolumeStateCreating, state: VolumePoolVolumeStateCold,
			wantStatus: failedPrecondition,
		},
		{
			name: "a busy volume can't be frozen",
			from: VolumePoolVolumeStateHot, busy: true, state: VolumePoolVolumeStateCold,
			wantStatus: failedPrecondition, wantMessage: "cannot be frozen: another operation is in progress on it",
		},
		{
			name: "a busy volume can't be made HOT",
			from: VolumePoolVolumeStateWarm, busy: true, state: VolumePoolVolumeStateHot, acls: nodeACLs,
			wantStatus: failedPrecondition, wantMessage: "another operation is in progress",
		},
		{
			name: "a busy volume can't be moved to WARM",
			from: VolumePoolVolumeStateHot, busy: true, state: VolumePoolVolumeStateWarm,
			wantStatus: failedPrecondition, wantMessage: "another operation is in progress",
		},
		{
			name: "IP ACLs on a volume moved to WARM",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateWarm, acls: nodeACLs,
			wantStatus: invalid,
		},
		{
			name: "IP ACLs on a volume to freeze",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateCold, acls: nodeACLs,
			wantStatus: invalid,
		},
		{
			name: "invalid IP ACLs",
			from: VolumePoolVolumeStateWarm, state: VolumePoolVolumeStateHot,
			acls:       []VolumePoolNfsExportOptions{{IpRanges: []string{"node-a"}, AccessMode: VolumePoolAccessModeReadWrite}},
			wantStatus: invalid,
		},
		{
			name: "unsupported target state",
			from: VolumePoolVolumeStateHot, state: VolumePoolVolumeStateCreating,
			wantStatus: invalid,
		},
		{
			name: "volume not found",
			from: VolumePoolVolumeStateHot, volume: pool + "/volumes/missing", state: VolumePoolVolumeStateCold,
			wantStatus: notFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newFakeVolumePoolVolume(t, pool, tc.from)
			if err := FakeSetVolumePoolVolumeBusy(manager, name, tc.busy); err != nil {
				t.Fatalf("FakeSetVolumePoolVolumeBusy() error = %v", err)
			}
			before := copyPoolVolume(manager.allocatedVolumes[name])
			volume := tc.volume
			if volume == "" {
				volume = name
			}

			got, err := manager.UpdateVolumePoolVolumeState(context.Background(), volume, tc.state, tc.acls)
			_, gotStatus := fakeVolumePoolErrorStatus(err)
			if (err != nil) != (tc.wantStatus != "") || gotStatus != tc.wantStatus || !strings.Contains(fmt.Sprint(err), tc.wantMessage) {
				t.Fatalf("UpdateVolumePoolVolumeState() error = %v (status %q), want status %q and a message containing %q", err, gotStatus, tc.wantStatus, tc.wantMessage)
			}
			stored := manager.allocatedVolumes[name]
			if err != nil {
				if diff := cmp.Diff(before, stored); diff != "" {
					t.Errorf("volume changed although the update was refused (-before +after):\n%s", diff)
				}
				return
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("returned volume mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, stored); diff != "" {
				t.Errorf("stored volume mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// The fake unfreezes volumes like the API does: onto a new share, HOT, with the
// requested IP ACLs, and fails with the API's HTTP errors.
func TestFakeUnfreezeVolumePoolVolume(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	nodeACLs := []VolumePoolNfsExportOptions{testVolumePoolNodeACL}
	const invalid, failedPrecondition, notFound = "INVALID_ARGUMENT", "FAILED_PRECONDITION", "NOT_FOUND"

	for _, tc := range []struct {
		name        string
		from        string // vol-1's state before the unfreeze
		busy        bool   // whether another operation holds vol-1
		volume      string // the volume to unfreeze, vol-1 if empty
		acls        []VolumePoolNfsExportOptions
		want        *PoolVolume
		wantStatus  string
		wantMessage string
	}{
		{
			name: "binds a new share and sets exactly the IP ACLs",
			from: VolumePoolVolumeStateCold, acls: nodeACLs,
			want: &PoolVolume{Name: name, IpAddress: "10.1.2.2", MountName: "share_1", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: nodeACLs},
		},
		{name: "a HOT volume can't be unfrozen", from: VolumePoolVolumeStateHot, acls: nodeACLs, wantStatus: failedPrecondition},
		{name: "a WARM volume can't be unfrozen", from: VolumePoolVolumeStateWarm, acls: nodeACLs, wantStatus: failedPrecondition},
		{name: "a busy volume can't be unfrozen", from: VolumePoolVolumeStateCold, busy: true, acls: nodeACLs, wantStatus: failedPrecondition, wantMessage: "has an ongoing operation"},
		{
			name:       "invalid IP ACLs",
			from:       VolumePoolVolumeStateCold,
			acls:       []VolumePoolNfsExportOptions{{AccessMode: VolumePoolAccessModeReadWrite}},
			wantStatus: invalid,
		},
		{name: "volume not found", from: VolumePoolVolumeStateCold, volume: pool + "/volumes/missing", acls: nodeACLs, wantStatus: notFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := newFakeVolumePoolVolume(t, pool, tc.from)
			if err := FakeSetVolumePoolVolumeBusy(manager, name, tc.busy); err != nil {
				t.Fatalf("FakeSetVolumePoolVolumeBusy() error = %v", err)
			}
			before := copyPoolVolume(manager.allocatedVolumes[name])
			volume := tc.volume
			if volume == "" {
				volume = name
			}

			got, err := manager.UnfreezeVolumePoolVolume(context.Background(), volume, tc.acls)
			_, gotStatus := fakeVolumePoolErrorStatus(err)
			if (err != nil) != (tc.wantStatus != "") || gotStatus != tc.wantStatus || !strings.Contains(fmt.Sprint(err), tc.wantMessage) {
				t.Fatalf("UnfreezeVolumePoolVolume() error = %v (status %q), want status %q and a message containing %q", err, gotStatus, tc.wantStatus, tc.wantMessage)
			}
			stored := manager.allocatedVolumes[name]
			if err != nil {
				if diff := cmp.Diff(before, stored); diff != "" {
					t.Errorf("volume changed although the unfreeze was refused (-before +after):\n%s", diff)
				}
				return
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("returned volume mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, stored); diff != "" {
				t.Errorf("stored volume mismatch (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("each unfreeze binds another share", func(t *testing.T) {
		ctx := context.Background()
		manager := newFakeVolumePoolVolume(t, pool, VolumePoolVolumeStateCold)
		first, err := manager.UnfreezeVolumePoolVolume(ctx, name, nodeACLs)
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v", err)
		}
		if _, err := manager.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateCold, nil); err != nil {
			t.Fatalf("UpdateVolumePoolVolumeState(COLD) error = %v", err)
		}
		second, err := manager.UnfreezeVolumePoolVolume(ctx, name, nodeACLs)
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v", err)
		}
		if first.IpAddress == second.IpAddress || first.MountName == second.MountName {
			t.Errorf("the unfreezes gave mount points %s:/%s and %s:/%s, want a new IP address and mount name each time", first.IpAddress, first.MountName, second.IpAddress, second.MountName)
		}
	})
}

// TestFakeVolumePoolVolumeBusy checks that a volume that the fake marks as busy
// can't be updated or deleted until the mark is cleared, as the API refuses
// these calls while another operation, such as the backup after a freeze, holds
// the volume.
func TestFakeVolumePoolVolumeBusy(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	ctx := context.Background()
	manager := newFakeVolumePoolVolume(t, pool, VolumePoolVolumeStateHot)
	if err := FakeSetVolumePoolVolumeBusy(manager, name, true); err != nil {
		t.Fatalf("FakeSetVolumePoolVolumeBusy() error = %v", err)
	}
	if _, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); !IsFailedPreconditionErr(err) || !strings.Contains(err.Error(), "conflicting operation") {
		t.Errorf("UpdateVolumePoolVolumeIpAcls() of a busy volume: error = %v, want HTTP 400 FAILED_PRECONDITION for a busy volume", err)
	}
	if err := manager.DeleteVolumePoolVolume(ctx, name); !IsFailedPreconditionErr(err) || !strings.Contains(err.Error(), "cannot be deleted: another operation is in progress on it") {
		t.Errorf("DeleteVolumePoolVolume() of a busy volume: error = %v, want HTTP 400 FAILED_PRECONDITION for a busy volume", err)
	}
	if err := FakeSetVolumePoolVolumeBusy(manager, name, false); err != nil {
		t.Fatalf("FakeSetVolumePoolVolumeBusy() error = %v", err)
	}
	if err := manager.DeleteVolumePoolVolume(ctx, name); err != nil {
		t.Errorf("DeleteVolumePoolVolume() after the mark was cleared: error = %v, want nil", err)
	}
	if err := FakeSetVolumePoolVolumeBusy(&gcfsServiceManager{}, name, true); err == nil {
		t.Errorf("FakeSetVolumePoolVolumeBusy() of the real service succeeded, want an error")
	}
}

// TestVolumePoolStateErrors_FakeMatchesRealClient checks, for each refusal of a
// state change or an unfreeze by the fake, that the fake's error and the real
// client's error for the same API answer satisfy the same predicates and get
// the same code, so that tests that use the fake take the branches that
// production takes.
func TestVolumePoolStateErrors_FakeMatchesRealClient(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	name := pool + "/volumes/vol-1"
	nodeACLs := []VolumePoolNfsExportOptions{testVolumePoolNodeACL}
	type classification struct {
		IsNotFoundErr            bool
		IsHTTPNotFoundErr        bool
		IsAbortedErr             bool
		IsAlreadyExistsErr       bool
		IsFailedPreconditionErr  bool
		IsHTTPTooManyRequestsErr bool
		StatusErrorCode          codes.Code
	}
	classify := func(err error) classification {
		return classification{
			IsNotFoundErr:            IsNotFoundErr(err),
			IsHTTPNotFoundErr:        IsHTTPNotFoundErr(err),
			IsAbortedErr:             IsAbortedErr(err),
			IsAlreadyExistsErr:       IsAlreadyExistsErr(err),
			IsFailedPreconditionErr:  IsFailedPreconditionErr(err),
			IsHTTPTooManyRequestsErr: IsHTTPTooManyRequestsErr(err),
			StatusErrorCode:          status.Code(StatusError(err)),
		}
	}
	makeWarm := func(m Service, volume string, acls []VolumePoolNfsExportOptions) error {
		_, err := m.UpdateVolumePoolVolumeState(context.Background(), volume, VolumePoolVolumeStateWarm, acls)
		return err
	}
	freeze := func(m Service, volume string, acls []VolumePoolNfsExportOptions) error {
		_, err := m.UpdateVolumePoolVolumeState(context.Background(), volume, VolumePoolVolumeStateCold, acls)
		return err
	}
	makeHot := func(m Service, volume string, acls []VolumePoolNfsExportOptions) error {
		_, err := m.UpdateVolumePoolVolumeState(context.Background(), volume, VolumePoolVolumeStateHot, acls)
		return err
	}
	unfreeze := func(m Service, volume string, acls []VolumePoolNfsExportOptions) error {
		_, err := m.UnfreezeVolumePoolVolume(context.Background(), volume, acls)
		return err
	}

	for _, tc := range []struct {
		name   string
		from   string
		busy   bool
		volume string
		acls   []VolumePoolNfsExportOptions
		call   func(m Service, volume string, acls []VolumePoolNfsExportOptions) error
	}{
		{name: "move to WARM of a missing volume", from: VolumePoolVolumeStateHot, volume: pool + "/volumes/missing", call: makeWarm},
		{name: "move to WARM with IP ACLs", from: VolumePoolVolumeStateHot, acls: nodeACLs, call: makeWarm},
		{name: "move to WARM of a busy volume", from: VolumePoolVolumeStateHot, busy: true, call: makeWarm},
		{name: "freeze of a missing volume", from: VolumePoolVolumeStateHot, volume: pool + "/volumes/missing", call: freeze},
		{name: "freeze with IP ACLs", from: VolumePoolVolumeStateHot, acls: nodeACLs, call: freeze},
		{name: "freeze of a busy volume", from: VolumePoolVolumeStateHot, busy: true, call: freeze},
		{name: "state change of a COLD volume", from: VolumePoolVolumeStateCold, acls: nodeACLs, call: makeHot},
		{name: "state change of a busy volume", from: VolumePoolVolumeStateWarm, busy: true, acls: nodeACLs, call: makeHot},
		{name: "state change of a volume being created", from: VolumePoolVolumeStateCreating, call: freeze},
		{name: "state change with invalid IP ACLs", from: VolumePoolVolumeStateWarm, acls: []VolumePoolNfsExportOptions{{AccessMode: VolumePoolAccessModeReadWrite}}, call: makeHot},
		{name: "unfreeze of a missing volume", from: VolumePoolVolumeStateCold, volume: pool + "/volumes/missing", acls: nodeACLs, call: unfreeze},
		{name: "unfreeze of a HOT volume", from: VolumePoolVolumeStateHot, acls: nodeACLs, call: unfreeze},
		{name: "unfreeze of a WARM volume", from: VolumePoolVolumeStateWarm, acls: nodeACLs, call: unfreeze},
		{name: "unfreeze of a busy volume", from: VolumePoolVolumeStateCold, busy: true, acls: nodeACLs, call: unfreeze},
		{name: "unfreeze with invalid IP ACLs", from: VolumePoolVolumeStateCold, acls: []VolumePoolNfsExportOptions{{AccessMode: VolumePoolAccessModeReadWrite}}, call: unfreeze},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeVolumePoolVolume(t, pool, tc.from)
			if err := FakeSetVolumePoolVolumeBusy(fake, name, tc.busy); err != nil {
				t.Fatalf("FakeSetVolumePoolVolumeBusy() error = %v", err)
			}
			volume := tc.volume
			if volume == "" {
				volume = name
			}
			fakeErr := tc.call(fake, volume, tc.acls)
			code, canonicalStatus := fakeVolumePoolErrorStatus(fakeErr)
			if code == 0 || canonicalStatus == "" {
				t.Fatalf("fake error = %v, want a googleapi error with a canonical status", fakeErr)
			}

			// The real client gets the same answer, in the API's format.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := json.Marshal(map[string]any{"error": map[string]any{
					"code":    code,
					"message": fakeErr.(*googleapi.Error).Message,
					"status":  canonicalStatus,
					"details": []any{map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": canonicalStatus, "domain": "file.googleapis.com"}},
				}})
				w.Header().Set("Content-Type", "application/json; charset=UTF-8")
				w.WriteHeader(code)
				w.Write(body)
			}))
			defer server.Close()
			realErr := tc.call(newVolumePoolTestManager(t, server), volume, tc.acls)

			if diff := cmp.Diff(classify(realErr), classify(fakeErr)); diff != "" {
				t.Errorf("the fake's error is classified unlike the real client's error (-real +fake):\n%s", diff)
			}
		})
	}
}

func TestValidateVolumePoolResourceName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid volume name", input: "projects/p1/locations/us-central1/volumePools/pool-1/volumes/vol-1"},
		{name: "allows special non-control chars for client escaping", input: "projects/p1/locations/us-central1/volumePools/pool?1"},
		{name: "empty string", input: "", wantErr: true},
		{name: "empty segment double slash", input: "projects//locations/us-central1", wantErr: true},
		{name: "leading slash", input: "/projects/p1", wantErr: true},
		{name: "trailing slash", input: "projects/p1/", wantErr: true},
		{name: "dot segment", input: "projects/p1/locations/./volumePools/pool-1", wantErr: true},
		{name: "dotdot segment", input: "projects/p1/locations/../volumePools/pool-1", wantErr: true},
		{name: "dotdot leaf segment", input: "projects/p1/locations/us-central1/volumePools/pool-1/volumes/..", wantErr: true},
		{name: "control char newline", input: "projects/p1/locations/us-central1\n/volumePools/pool-1", wantErr: true},
		{name: "control char nul", input: "projects/p1/locations/us-central1\x00/volumePools/pool-1", wantErr: true},
		{name: "control char del", input: "projects/p1/locations/us-central1\x7f/volumePools/pool-1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateVolumePoolResourceName(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateVolumePoolResourceName(%q) = %v; wantErr %v", tc.input, err, tc.wantErr)
			}
		})
	}

	// Verify none of the Volume Pool REST methods send HTTP requests for traversal names.
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	mgr := newVolumePoolTestManager(t, server)
	badName := "projects/p1/locations/us-central1/volumePools/pool-1/volumes/.."
	if _, err := mgr.CreateVolumePoolVolume(context.Background(), "projects/p1/locations/../volumePools/pool-1", "vol-1", 0); err == nil {
		t.Errorf("CreateVolumePoolVolume with .. segment unexpectedly succeeded")
	}
	if _, err := mgr.GetVolumePoolVolume(context.Background(), badName); err == nil {
		t.Errorf("GetVolumePoolVolume with .. segment unexpectedly succeeded")
	}
	if err := mgr.DeleteVolumePoolVolume(context.Background(), badName); err == nil {
		t.Errorf("DeleteVolumePoolVolume with .. segment unexpectedly succeeded")
	}
	if _, err := mgr.UpdateVolumePoolVolumeIpAcls(context.Background(), badName, nil); err == nil {
		t.Errorf("UpdateVolumePoolVolumeIpAcls with .. segment unexpectedly succeeded")
	}
	if _, err := mgr.UpdateVolumePoolVolumeState(context.Background(), badName, VolumePoolVolumeStateWarm, nil); err == nil {
		t.Errorf("UpdateVolumePoolVolumeState with .. segment unexpectedly succeeded")
	}
	if _, err := mgr.UnfreezeVolumePoolVolume(context.Background(), badName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil {
		t.Errorf("UnfreezeVolumePoolVolume with .. segment unexpectedly succeeded")
	}
	if requests != 0 {
		t.Errorf("server received %d requests for invalid resource names, want 0", requests)
	}
}

func TestStartVolumePoolUnfreeze_OperationNameValidation(t *testing.T) {
	const (
		volProjectID  = "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-1"
		volProjectNum = "projects/123456789/locations/us-central1/volumePools/test-pool/volumes/vol-1"
	)
	for _, tc := range []struct {
		name    string
		volume  string
		opName  string
		wantErr bool
	}{
		{name: "matching project ID and location", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1"},
		{name: "numeric project number for project ID volume", volume: volProjectID, opName: "projects/123456789/locations/us-central1/operations/op-1"},
		{name: "string project ID for numeric project number volume", volume: volProjectNum, opName: "projects/test-project/locations/us-central1/operations/op-1"},
		{name: "matching numeric project number", volume: volProjectNum, opName: "projects/123456789/locations/us-central1/operations/op-1"},
		{name: "empty operation name", volume: volProjectID, opName: "", wantErr: true},
		{name: "malformed path", volume: volProjectID, opName: "operations/op-1", wantErr: true},
		{name: "extra trailing segment", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1/extra", wantErr: true},
		{name: "cross-project ID", volume: volProjectID, opName: "projects/other-project/locations/us-central1/operations/op-1", wantErr: true},
		{name: "cross-project numeric number", volume: volProjectNum, opName: "projects/999999999/locations/us-central1/operations/op-1", wantErr: true},
		{name: "cross-location", volume: volProjectID, opName: "projects/test-project/locations/us-east1/operations/op-1", wantErr: true},
		{name: "dotdot traversal in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/..", wantErr: true},
		{name: "dot segment in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/.", wantErr: true},
		{name: "query string in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1?alt=json", wantErr: true},
		{name: "fragment in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1#frag", wantErr: true},
		{name: "backslash in op ID", volume: volProjectID, opName: `projects/test-project/locations/us-central1/operations/op\1`, wantErr: true},
		{name: "percent-encoded traversal in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1%2f..%2fother", wantErr: true},
		{name: "control char in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op-1\n", wantErr: true},
		{name: "space in op ID", volume: volProjectID, opName: "projects/test-project/locations/us-central1/operations/op 1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"name": tc.opName, "done": false})
					return
				}
				polls++
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"name": tc.opName, "done": true})
			}))
			defer server.Close()

			mgr := newVolumePoolTestManager(t, server)
			if tc.wantErr {
				if _, err := mgr.UnfreezeVolumePoolVolume(context.Background(), tc.volume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil {
					t.Fatalf("UnfreezeVolumePoolVolume() accepted invalid op.Name %q, want error", tc.opName)
				}
				if polls != 0 {
					t.Errorf("operationsService.Get was polled %d times for invalid op.Name %q, want 0", polls, tc.opName)
				}
				return
			}
			op, err := mgr.startVolumePoolUnfreeze(context.Background(), tc.volume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
			if err != nil {
				t.Fatalf("startVolumePoolUnfreeze() rejected valid op.Name %q: %v", tc.opName, err)
			}
			if op.Name != tc.opName {
				t.Errorf("op.Name = %q, want %q", op.Name, tc.opName)
			}
		})
	}
}

func TestVolumePoolResponseBodyLimit(t *testing.T) {
	const name = "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-1"

	t.Run("oversized_json_response_rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"name":"`)
			chunk := strings.Repeat("a", 64*1024)
			for written := 0; written < maxVolumePoolResponseBytes+1024*1024; written += len(chunk) {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
			_, _ = io.WriteString(w, `"}`)
		}))
		defer server.Close()
		mgr := newVolumePoolTestManager(t, server)
		if _, err := mgr.GetVolumePoolVolume(context.Background(), name); err == nil {
			t.Fatalf("GetVolumePoolVolume() with >%d-byte response succeeded, want error", maxVolumePoolResponseBytes)
		}
		if _, err := mgr.UpdateVolumePoolVolumeState(context.Background(), name, VolumePoolVolumeStateWarm, nil); err == nil {
			t.Fatalf("UpdateVolumePoolVolumeState() with >%d-byte response succeeded, want error", maxVolumePoolResponseBytes)
		}
		if _, err := mgr.UnfreezeVolumePoolVolume(context.Background(), name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil {
			t.Fatalf("UnfreezeVolumePoolVolume() with >%d-byte response succeeded, want error", maxVolumePoolResponseBytes)
		}
	})

	t.Run("oversized_valid_padded_2xx_response_rejected", func(t *testing.T) {
		const parentPool = "projects/test-project/locations/us-central1/volumePools/test-pool"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			switch {
			case r.Method == http.MethodDelete:
				_, _ = io.WriteString(w, `{}`)
			case strings.HasSuffix(r.URL.Path, ":unfreeze"):
				_, _ = io.WriteString(w, `{"name":"projects/test-project/locations/us-central1/operations/op-1","done":true}`)
			default:
				_, _ = fmt.Fprintf(w, `{"name":%q,"state":"HOT"}`, name)
			}
			// Trailing whitespace keeps the truncated 10 MiB prefix valid JSON,
			// so only an explicit >10 MiB check catches the oversized body.
			chunk := strings.Repeat(" ", 64*1024)
			for written := 0; written < maxVolumePoolResponseBytes+1024*1024; written += len(chunk) {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
		}))
		defer server.Close()
		mgr := newVolumePoolTestManager(t, server)
		wantLimit := fmt.Sprintf("exceeds %d byte limit", maxVolumePoolResponseBytes)
		if _, err := mgr.CreateVolumePoolVolume(context.Background(), parentPool, "vol-1", 0); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("CreateVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := mgr.GetVolumePoolVolume(context.Background(), name); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("GetVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if err := mgr.DeleteVolumePoolVolume(context.Background(), name); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("DeleteVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := mgr.UpdateVolumePoolVolumeIpAcls(context.Background(), name, nil); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UpdateVolumePoolVolumeIpAcls() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := mgr.UpdateVolumePoolVolumeState(context.Background(), name, VolumePoolVolumeStateWarm, nil); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UpdateVolumePoolVolumeState() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := mgr.UnfreezeVolumePoolVolume(context.Background(), name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UnfreezeVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
	})

	t.Run("exact_limit_boundary", func(t *testing.T) {
		const limit = 32
		for _, tc := range []struct {
			name    string
			status  int
			bodyLen int
			chunked bool
			wantErr bool
		}{
			{name: "chunked 2xx at exact limit succeeds", status: http.StatusOK, bodyLen: limit, chunked: true},
			{name: "chunked 2xx one byte over limit fails", status: http.StatusOK, bodyLen: limit + 1, chunked: true, wantErr: true},
			{name: "content-length 2xx at exact limit succeeds", status: http.StatusOK, bodyLen: limit},
			{name: "content-length 2xx one byte over limit fails", status: http.StatusOK, bodyLen: limit + 1, wantErr: true},
			{name: "non-2xx over limit truncates cleanly", status: http.StatusInternalServerError, bodyLen: limit + 10, chunked: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !tc.chunked {
						w.Header().Set("Content-Length", fmt.Sprintf("%d", tc.bodyLen))
					}
					w.WriteHeader(tc.status)
					if tc.chunked {
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
					}
					_, _ = io.WriteString(w, strings.Repeat("a", tc.bodyLen))
				}))
				defer server.Close()

				client := limitResponseBodyClient(server.Client(), limit)
				resp, err := client.Get(server.URL)
				if err != nil {
					t.Fatalf("Get() error = %v", err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if tc.wantErr {
					if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeds %d byte limit", limit)) {
						t.Fatalf("ReadAll() error = %v, want error exceeding %d bytes", err, limit)
					}
					if len(body) > limit {
						t.Errorf("ReadAll() read %d bytes, want <= %d", len(body), limit)
					}
					return
				}
				if err != nil {
					t.Fatalf("ReadAll() unexpected error = %v", err)
				}
				wantLen := min(tc.bodyLen, limit)
				if len(body) != wantLen {
					t.Errorf("ReadAll() len = %d, want %d", len(body), wantLen)
				}
			})
		}
	})

	t.Run("oversized_error_response_capped", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			chunk := strings.Repeat("x", 64*1024)
			for written := 0; written < maxVolumePoolResponseBytes+1024*1024; written += len(chunk) {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
		}))
		defer server.Close()
		mgr := newVolumePoolTestManager(t, server)
		_, err := mgr.GetVolumePoolVolume(context.Background(), name)
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) {
			t.Fatalf("GetVolumePoolVolume() error = %v, want *googleapi.Error", err)
		}
		if len(apiErr.Body) > maxVolumePoolResponseBytes {
			t.Errorf("googleapi.Error body length = %d, want <= %d", len(apiErr.Body), maxVolumePoolResponseBytes)
		}
	})

	t.Run("regional_endpoint_enforces_response_body_limit", func(t *testing.T) {
		const (
			parentPool = "projects/test-project/locations/us-central1/volumePools/test-pool"
			opName     = "projects/test-project/locations/us-central1/operations/op-1"
			wantHost   = "file.us-central1.rep.googleapis.com"
		)
		padding := strings.Repeat(" ", maxVolumePoolResponseBytes+1024)
		wantLimit := fmt.Sprintf("exceeds %d byte limit", maxVolumePoolResponseBytes)

		var gotHosts []string
		var returnErrorBody bool
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotHosts = append(gotHosts, r.URL.Host)
				if returnErrorBody {
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Header:     http.Header{"Content-Type": []string{"text/plain"}},
						Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", maxVolumePoolResponseBytes+1024))),
					}, nil
				}
				var prefix string
				switch {
				case r.Method == http.MethodDelete:
					prefix = `{}`
				case strings.HasSuffix(r.URL.Path, ":unfreeze"):
					prefix = fmt.Sprintf(`{"name":%q,"done":true}`, opName)
				default:
					prefix = fmt.Sprintf(`{"name":%q,"state":"HOT"}`, name)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(io.MultiReader(strings.NewReader(prefix), strings.NewReader(padding))),
				}, nil
			}),
		}

		svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
		if err != nil {
			t.Fatalf("NewGCFSService() error = %v", err)
		}
		ctx := t.Context()

		if _, err := svc.CreateVolumePoolVolume(ctx, parentPool, "vol-1", 0); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("CreateVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := svc.GetVolumePoolVolume(ctx, name); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("GetVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if err := svc.DeleteVolumePoolVolume(ctx, name); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("DeleteVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := svc.UpdateVolumePoolVolumeIpAcls(ctx, name, nil); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UpdateVolumePoolVolumeIpAcls() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := svc.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateWarm, nil); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UpdateVolumePoolVolumeState() error = %v, want error containing %q", err, wantLimit)
		}
		if _, err := svc.UnfreezeVolumePoolVolume(ctx, name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil || !strings.Contains(err.Error(), wantLimit) {
			t.Errorf("UnfreezeVolumePoolVolume() error = %v, want error containing %q", err, wantLimit)
		}

		returnErrorBody = true
		_, err = svc.GetVolumePoolVolume(ctx, name)
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) {
			t.Fatalf("GetVolumePoolVolume() error = %v, want *googleapi.Error", err)
		}
		if len(apiErr.Body) > maxVolumePoolResponseBytes {
			t.Errorf("regional googleapi.Error body length = %d, want <= %d", len(apiErr.Body), maxVolumePoolResponseBytes)
		}

		for i, h := range gotHosts {
			if h != wantHost {
				t.Errorf("request %d host = %q, want %q", i, h, wantHost)
			}
		}
		if len(gotHosts) != 7 {
			t.Errorf("got %d requests, want 7", len(gotHosts))
		}
	})
}

func TestCloudInstanceToServiceInstance_Validation(t *testing.T) {
	t.Parallel()

	const validURI = "projects/proj/locations/loc/instances/inst1"

	cases := []struct {
		name        string
		instance    *filev1beta1.Instance
		wantErrText string
		want        *ServiceInstance
	}{
		{
			name:        "nil instance",
			instance:    nil,
			wantErrText: "instance is nil",
		},
		{
			name: "invalid URI",
			instance: &filev1beta1.Instance{
				Name:       "invalid-uri",
				Networks:   []*filev1beta1.NetworkConfig{{Network: "net1"}},
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
			},
			wantErrText: "failed to parse uri",
		},
		{
			name: "empty Networks",
			instance: &filev1beta1.Instance{
				Name:       validURI,
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
			},
			wantErrText: "has no network configuration",
		},
		{
			name: "nil Networks[0]",
			instance: &filev1beta1.Instance{
				Name:       validURI,
				Networks:   []*filev1beta1.NetworkConfig{nil},
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
			},
			wantErrText: "has no network configuration",
		},
		{
			name: "empty FileShares",
			instance: &filev1beta1.Instance{
				Name:     validURI,
				Networks: []*filev1beta1.NetworkConfig{{Network: "net1"}},
			},
			wantErrText: "has no file shares",
		},
		{
			name: "nil FileShares[0]",
			instance: &filev1beta1.Instance{
				Name:       validURI,
				Networks:   []*filev1beta1.NetworkConfig{{Network: "net1"}},
				FileShares: []*filev1beta1.FileShareConfig{nil},
			},
			wantErrText: "has no file shares",
		},
		{
			name: "valid instance",
			instance: &filev1beta1.Instance{
				Name:       validURI,
				Tier:       "STANDARD",
				KmsKeyName: "projects/proj/locations/loc/keyRings/kr/cryptoKeys/ck",
				Labels:     map[string]string{"env": "test"},
				State:      "READY",
				Protocol:   "NFS_V3",
				Networks: []*filev1beta1.NetworkConfig{
					{
						Network:         "net1",
						IpAddresses:     []string{"10.0.0.2"},
						ReservedIpRange: "10.0.0.0/29",
						ConnectMode:     "DIRECT_PEERING",
						PscConfig:       &filev1beta1.PscConfig{EndpointProject: "endpoint-proj"},
					},
				},
				FileShares: []*filev1beta1.FileShareConfig{
					{
						Name:         "vol1",
						CapacityGb:   1024,
						SourceBackup: "projects/proj/locations/loc/backups/bk1",
					},
				},
				PerformanceConfig: &filev1beta1.PerformanceConfig{
					FixedIops: &filev1beta1.FixedIOPS{MaxIops: 4000},
				},
			},
			want: &ServiceInstance{
				Project:  "proj",
				Location: "loc",
				Name:     "inst1",
				Tier:     "STANDARD",
				Volume: Volume{
					Name:      "vol1",
					SizeBytes: 1024 * util.Gb,
				},
				Network: Network{
					Name:               "net1",
					Ip:                 "10.0.0.2",
					ReservedIpRange:    "10.0.0.0/29",
					ConnectMode:        "DIRECT_PEERING",
					PscEndpointProject: "endpoint-proj",
				},
				KmsKeyName:        "projects/proj/locations/loc/keyRings/kr/cryptoKeys/ck",
				Labels:            map[string]string{"env": "test"},
				State:             "READY",
				BackupSource:      "projects/proj/locations/loc/backups/bk1",
				Protocol:          "NFS_V3",
				PerformanceConfig: &PerformanceConfig{FixedIOPS: 4000},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := cloudInstanceToServiceInstance(tc.instance)
			if tc.wantErrText != "" {
				if err == nil {
					t.Fatalf("cloudInstanceToServiceInstance() = %+v, nil; want error containing %q", got, tc.wantErrText)
				}
				if !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("cloudInstanceToServiceInstance() error = %q, want substring %q", err.Error(), tc.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("cloudInstanceToServiceInstance() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("cloudInstanceToServiceInstance() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestListInstances_SkipsNilAndEmptyFileShares(t *testing.T) {
	t.Parallel()

	t.Run("skips nil and multi-share entries", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1beta1/projects/proj/locations/-/instances" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"instances": [
					null,
					{
						"name": "projects/proj/locations/loc/instances/multishare-inst",
						"tier": "ENTERPRISE",
						"networks": [{"network": "net1"}]
					},
					{
						"name": "projects/proj/locations/loc/instances/single-inst",
						"tier": "STANDARD",
						"fileShares": [{"name": "vol1", "capacityGb": "1024"}],
						"networks": [{"network": "net1", "ipAddresses": ["10.0.0.2"]}]
					}
				]
			}`)
		}))
		defer ts.Close()

		ctx := context.Background()
		svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
		if err != nil {
			t.Fatalf("failed to create file service: %v", err)
		}
		mgr := &gcfsServiceManager{
			instancesService: filev1beta1.NewProjectsLocationsInstancesService(svc),
		}

		got, err := mgr.ListInstances(ctx, &ServiceInstance{Project: "proj"})
		if err != nil {
			t.Fatalf("ListInstances() unexpected error: %v", err)
		}
		want := []*ServiceInstance{
			{
				Project:  "proj",
				Location: "loc",
				Name:     "single-inst",
				Tier:     "STANDARD",
				Volume:   Volume{Name: "vol1", SizeBytes: 1024 * util.Gb},
				Network:  Network{Name: "net1", Ip: "10.0.0.2"},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("ListInstances() mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("returns error on instance missing networks", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1beta1/projects/proj/locations/-/instances" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"instances": [
					{
						"name": "projects/proj/locations/loc/instances/broken-inst",
						"tier": "STANDARD",
						"fileShares": [{"name": "vol1", "capacityGb": "1024"}]
					}
				]
			}`)
		}))
		defer ts.Close()

		ctx := context.Background()
		svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
		if err != nil {
			t.Fatalf("failed to create file service: %v", err)
		}
		mgr := &gcfsServiceManager{
			instancesService: filev1beta1.NewProjectsLocationsInstancesService(svc),
		}

		if _, err := mgr.ListInstances(ctx, &ServiceInstance{Project: "proj"}); err == nil || !strings.Contains(err.Error(), "has no network configuration") {
			t.Fatalf("ListInstances() error = %v, want error containing %q", err, "has no network configuration")
		}
	})

	t.Run("returns Unavailable on null JSON page", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1beta1/projects/proj/locations/-/instances" {
				t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `null`)
		}))
		defer ts.Close()

		ctx := context.Background()
		svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
		if err != nil {
			t.Fatalf("failed to create file service: %v", err)
		}
		mgr := &gcfsServiceManager{
			instancesService: filev1beta1.NewProjectsLocationsInstancesService(svc),
		}

		got, err := mgr.ListInstances(ctx, &ServiceInstance{Project: "proj"})
		if err == nil {
			t.Fatalf("ListInstances() = %+v, nil; want Unavailable error", got)
		}
		if got != nil {
			t.Errorf("ListInstances() returned non-nil slice %+v on error", got)
		}
		if gotCode := status.Code(StatusError(err)); gotCode != codes.Unavailable {
			t.Fatalf("StatusError code = %v, want %v (err=%v)", gotCode, codes.Unavailable, err)
		}
		if !strings.Contains(err.Error(), "empty response") {
			t.Errorf("ListInstances() error = %q, want substring %q", err.Error(), "empty response")
		}
	})

	t.Run("returns error on instance with nil fileShare entry", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1beta1/projects/proj/locations/-/instances" {
				t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"instances": [
					{
						"name": "projects/proj/locations/loc/instances/nil-share-inst",
						"tier": "STANDARD",
						"fileShares": [null],
						"networks": [{"network": "net1"}]
					}
				]
			}`)
		}))
		defer ts.Close()

		ctx := context.Background()
		svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
		if err != nil {
			t.Fatalf("failed to create file service: %v", err)
		}
		mgr := &gcfsServiceManager{
			instancesService: filev1beta1.NewProjectsLocationsInstancesService(svc),
		}

		if _, err := mgr.ListInstances(ctx, &ServiceInstance{Project: "proj"}); err == nil || !strings.Contains(err.Error(), "has no file shares") {
			t.Fatalf("ListInstances() error = %v, want error containing %q", err, "has no file shares")
		}
	})
}

func TestGetInstance_ConversionErrorIsTemporaryUnavailable(t *testing.T) {
	t.Parallel()

	const instancePath = "/v1beta1/projects/proj/locations/loc/instances/inst1"

	tests := []struct {
		name             string
		body             string
		wantErrSubstring string
	}{
		{
			name:             "missing Networks",
			body:             `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[{"name":"vol1","capacityGb":"1024"}]}`,
			wantErrSubstring: "has no network configuration",
		},
		{
			name:             "nil Networks entry",
			body:             `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[{"name":"vol1","capacityGb":"1024"}],"networks":[null]}`,
			wantErrSubstring: "has no network configuration",
		},
		{
			name:             "missing FileShares",
			body:             `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","networks":[{"network":"net1"}]}`,
			wantErrSubstring: "has no file shares",
		},
		{
			name:             "nil FileShares entry",
			body:             `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[null],"networks":[{"network":"net1"}]}`,
			wantErrSubstring: "has no file shares",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != instancePath {
					t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.body)
			}))
			defer ts.Close()

			ctx := context.Background()
			svc, err := filev1beta1.NewService(ctx, option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
			if err != nil {
				t.Fatalf("failed to create file service: %v", err)
			}
			mgr := &gcfsServiceManager{
				instancesService: filev1beta1.NewProjectsLocationsInstancesService(svc),
			}

			got, err := mgr.GetInstance(ctx, &ServiceInstance{Project: "proj", Location: "loc", Name: "inst1"})
			if err == nil {
				t.Fatalf("GetInstance() = %+v, nil; want Unavailable error", got)
			}
			if got != nil {
				t.Errorf("GetInstance() returned non-nil instance %+v on error", got)
			}
			if gotCode := status.Code(StatusError(err)); gotCode != codes.Unavailable {
				t.Fatalf("StatusError code = %v, want %v (err=%v)", gotCode, codes.Unavailable, err)
			}
			if IsNotFoundErr(err) {
				t.Errorf("IsNotFoundErr(%v) = true, want false", err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstring) {
				t.Errorf("GetInstance() error = %q, want substring %q", err.Error(), tc.wantErrSubstring)
			}
		})
	}
}

func TestResolveOpPollOpts(t *testing.T) {
	want := PollOpts{Interval: 5 * time.Second, Timeout: 5 * time.Minute}
	if got := (&gcfsServiceManager{}).resolveOpPollOpts(); got != want {
		t.Errorf("resolveOpPollOpts() = %+v, want defaults %+v", got, want)
	}
	want = PollOpts{Interval: time.Millisecond, Timeout: time.Second}
	if got := (&gcfsServiceManager{opPoll: want}).resolveOpPollOpts(); got != want {
		t.Errorf("resolveOpPollOpts() = %+v, want overrides %+v", got, want)
	}
}

// Not parallel, because it captures klog output.
func TestResizeInstancePostResizeVerification(t *testing.T) {
	const (
		instancePath  = "/v1beta1/projects/proj/locations/loc/instances/inst1"
		operationPath = "/v1beta1/projects/proj/locations/loc/operations/op1"
	)

	preRules := []*filev1beta1.NfsExportOptions{
		{
			AccessMode: "READ_WRITE",
			IpRanges:   []string{"10.10.0.4/32"},
			SquashMode: "ROOT_SQUASH",
			AnonUid:    1000,
			AnonGid:    2000,
			Network:    "projects/proj/global/networks/custom-vpc",
		},
	}
	modifiedRules := []*filev1beta1.NfsExportOptions{
		{
			AccessMode: "READ_ONLY",
			IpRanges:   []string{"10.20.0.0/24"},
			SquashMode: "NO_ROOT_SQUASH",
			Network:    "projects/proj/global/networks/custom-vpc",
		},
	}

	makeInstance := func(capGb int64, opts []*filev1beta1.NfsExportOptions) *filev1beta1.Instance {
		return &filev1beta1.Instance{
			Name: "projects/proj/locations/loc/instances/inst1",
			Tier: "STANDARD",
			FileShares: []*filev1beta1.FileShareConfig{
				{
					Name:             "vol1",
					CapacityGb:       capGb,
					NfsExportOptions: opts,
				},
			},
			Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
		}
	}

	tests := []struct {
		name             string
		preInstance      *filev1beta1.Instance
		postHTTPStatus   int
		postRawBody      string
		postInstance     *filev1beta1.Instance
		cancelPostGet    bool
		wantErrCode      codes.Code
		wantErrSubstring string
		wantIsNotFound   bool
		wantClearedLog   bool
	}{
		{
			name:           "cleared export options (omitted) after resize succeeds",
			preInstance:    makeInstance(1024, preRules),
			postHTTPStatus: http.StatusOK,
			postInstance:   makeInstance(2048, nil),
			wantClearedLog: true,
		},
		{
			name:           "cleared export options (explicit empty array) after resize succeeds",
			preInstance:    makeInstance(1024, preRules),
			postHTTPStatus: http.StatusOK,
			postRawBody:    `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[{"name":"vol1","capacityGb":"2048","nfsExportOptions":[]}],"networks":[{"network":"custom-vpc"}]}`,
			wantClearedLog: true,
		},
		{
			name:           "empty fileShares after resize returns error",
			preInstance:    makeInstance(1024, preRules),
			postHTTPStatus: http.StatusOK,
			postInstance: &filev1beta1.Instance{
				Name:     "projects/proj/locations/loc/instances/inst1",
				Tier:     "STANDARD",
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "has no file shares",
		},
		{
			name:             "nil fileShares entry after resize returns error",
			preInstance:      makeInstance(1024, preRules),
			postHTTPStatus:   http.StatusOK,
			postRawBody:      `{"name":"projects/proj/locations/loc/instances/inst1","tier":"STANDARD","fileShares":[null],"networks":[{"network":"custom-vpc"}]}`,
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "has no file shares",
		},
		{
			name:           "multiple fileShares after resize uses the first one",
			preInstance:    makeInstance(1024, nil),
			postHTTPStatus: http.StatusOK,
			postInstance: &filev1beta1.Instance{
				Name: "projects/proj/locations/loc/instances/inst1",
				Tier: "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{
					{Name: "vol1", CapacityGb: 2048},
					{Name: "vol2", CapacityGb: 1024},
				},
				Networks: []*filev1beta1.NetworkConfig{{Network: "custom-vpc"}},
			},
		},
		{
			name:           "different non-empty export options after resize succeeds",
			preInstance:    makeInstance(1024, preRules),
			postHTTPStatus: http.StatusOK,
			postInstance:   makeInstance(2048, modifiedRules),
		},
		{
			name:           "no export options before and after resize succeeds",
			preInstance:    makeInstance(1024, nil),
			postHTTPStatus: http.StatusOK,
			postInstance:   makeInstance(2048, nil),
		},
		{
			name:             "post-resize GET HTTP 404 with notFound reason returns NotFound",
			preInstance:      makeInstance(1024, preRules),
			postHTTPStatus:   http.StatusNotFound,
			postRawBody:      `{"error":{"code":404,"message":"not found","errors":[{"reason":"notFound","message":"not found"}]}}`,
			wantErrCode:      codes.NotFound,
			wantErrSubstring: "after resize",
			wantIsNotFound:   true,
		},
		{
			name:             "post-resize GET bare AIP-193 HTTP 404 returns Unavailable",
			preInstance:      makeInstance(1024, preRules),
			postHTTPStatus:   http.StatusNotFound,
			postRawBody:      `{"error":{"code":404,"message":"Resource not found.","status":"NOT_FOUND"}}`,
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "after resize",
			wantIsNotFound:   false,
		},
		{
			name:             "post-resize GET HTTP 500 returns Unavailable",
			preInstance:      makeInstance(1024, preRules),
			postHTTPStatus:   http.StatusInternalServerError,
			postRawBody:      `{"error":{"code":500,"message":"context deadline exceeded"}}`,
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "after resize",
		},
		{
			name:             "context canceled during post-resize GET returns Unavailable",
			preInstance:      makeInstance(1024, preRules),
			cancelPostGet:    true,
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: context.Canceled.Error(),
		},
		{
			name:             "post-resize GET null JSON body returns Unavailable",
			preInstance:      makeInstance(1024, preRules),
			postHTTPStatus:   http.StatusOK,
			postRawBody:      `null`,
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "after resize",
		},
		{
			name:           "post-resize GET instance missing networks returns error without panic",
			preInstance:    makeInstance(1024, nil),
			postHTTPStatus: http.StatusOK,
			postInstance: &filev1beta1.Instance{
				Name:       "projects/proj/locations/loc/instances/inst1",
				Tier:       "STANDARD",
				FileShares: []*filev1beta1.FileShareConfig{{Name: "vol1", CapacityGb: 2048}},
			},
			wantErrCode:      codes.Unavailable,
			wantErrSubstring: "has no network configuration",
		},
	}

	// Operation polls are not recorded: how often to poll is up to waitForOp.
	wantCallSeq := []string{"GET instance", "PATCH instance", "GET instance"}
	clearedLog := regexp.MustCompile(`(?m)^E.*has no NFS export options after resize`)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var callSeq []string
			var instanceGets int

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == operationPath:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":true}`)
					return
				case r.Method == http.MethodPatch && r.URL.Path == instancePath:
					mu.Lock()
					callSeq = append(callSeq, "PATCH instance")
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"name":"projects/proj/locations/loc/operations/op1","done":false}`)
					return
				case r.Method == http.MethodGet && r.URL.Path == instancePath:
					mu.Lock()
					callSeq = append(callSeq, "GET instance")
					instanceGets++
					callNum := instanceGets
					mu.Unlock()
					if callNum == 1 {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(tc.preInstance)
						return
					}
					if tc.cancelPostGet {
						cancel()
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Error("post-resize GET was not canceled with the caller's context")
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.postHTTPStatus != http.StatusOK {
						w.WriteHeader(tc.postHTTPStatus)
					}
					if tc.postRawBody != "" {
						fmt.Fprint(w, tc.postRawBody)
						return
					}
					_ = json.NewEncoder(w).Encode(tc.postInstance)
					return
				default:
					t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			svc, err := filev1beta1.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithHTTPClient(ts.Client()))
			if err != nil {
				t.Fatalf("failed to create file service: %v", err)
			}
			mgr := &gcfsServiceManager{
				instancesService:  filev1beta1.NewProjectsLocationsInstancesService(svc),
				operationsService: filev1beta1.NewProjectsLocationsOperationsService(svc),
				opPoll:            PollOpts{Interval: time.Millisecond, Timeout: 5 * time.Second},
			}

			si := &ServiceInstance{
				Project:  "proj",
				Location: "loc",
				Name:     "inst1",
				Tier:     "STANDARD",
				Volume:   Volume{Name: "vol1", SizeBytes: 2048 * util.Gb},
				Network:  Network{Name: "custom-vpc"},
			}

			var logs bytes.Buffer
			defer klog.CaptureState().Restore()
			klog.SetOutput(&logs)
			klog.LogToStderr(false)
			got, err := mgr.ResizeInstance(ctx, si)
			ts.Close()

			if gotLog := clearedLog.Match(logs.Bytes()); gotLog != tc.wantClearedLog {
				t.Errorf("logged cleared export options = %v, want %v; logs:\n%s", gotLog, tc.wantClearedLog, logs.String())
			}

			mu.Lock()
			gotSeq := append([]string(nil), callSeq...)
			mu.Unlock()

			if diff := cmp.Diff(wantCallSeq, gotSeq); diff != "" {
				t.Errorf("request sequence mismatch (-want +got):\n%s", diff)
			}

			if tc.wantErrCode != codes.OK {
				if err == nil {
					t.Fatalf("ResizeInstance() = %+v, nil; want error with code %v", got, tc.wantErrCode)
				}
				if got != nil {
					t.Errorf("ResizeInstance() returned non-nil instance %+v on error", got)
				}
				if gotCode := status.Code(StatusError(err)); gotCode != tc.wantErrCode {
					t.Fatalf("StatusError code = %v, want %v (err=%v)", gotCode, tc.wantErrCode, err)
				}
				if tc.wantErrSubstring != "" && !strings.Contains(err.Error(), tc.wantErrSubstring) {
					t.Errorf("ResizeInstance() error = %q, want substring %q", err.Error(), tc.wantErrSubstring)
				}
				if gotIsNotFound := IsNotFoundErr(err); gotIsNotFound != tc.wantIsNotFound {
					t.Errorf("IsNotFoundErr(%v) = %v, want %v", err, gotIsNotFound, tc.wantIsNotFound)
				}
				return
			}

			if err != nil {
				t.Fatalf("ResizeInstance() unexpected error: %v", err)
			}
			if got == nil || got.Volume.SizeBytes != 2048*util.Gb {
				t.Errorf("ResizeInstance() returned %+v, want SizeBytes %d", got, 2048*util.Gb)
			}
		})
	}
}

// TestVolumePoolNullResponseBody checks that HTTP 200/201 responses carrying a
// JSON null body return a clean error instead of panicking on a nil decoded
// struct, and that waitForVolumePoolOp does not loop silently if an operation
// poll decodes to nil.
func TestVolumePoolNullResponseBody(t *testing.T) {
	const (
		parentPool = "projects/test-project/locations/us-central1/volumePools/test-pool"
		name       = parentPool + "/volumes/vol-1"
	)

	for _, statusCode := range []int{http.StatusOK, http.StatusCreated} {
		t.Run(fmt.Sprintf("CreateVolumePoolVolume_HTTP_%d_null", statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(statusCode)
				_, _ = io.WriteString(w, "null")
			}))
			defer server.Close()
			mgr := newVolumePoolTestManager(t, server)
			if vol, err := mgr.CreateVolumePoolVolume(context.Background(), parentPool, "vol-1", 0); err == nil || vol != nil {
				t.Fatalf("CreateVolumePoolVolume() with HTTP %d null = %v, %v; want nil and error", statusCode, vol, err)
			}
		})
	}

	t.Run("all_200_null_responses_return_error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "null")
		}))
		defer server.Close()
		mgr := newVolumePoolTestManager(t, server)
		ctx := context.Background()

		if vol, err := mgr.GetVolumePoolVolume(ctx, name); err == nil || vol != nil {
			t.Errorf("GetVolumePoolVolume() with HTTP 200 null = %v, %v; want nil and error", vol, err)
		}
		if err := mgr.DeleteVolumePoolVolume(ctx, name); err == nil {
			t.Errorf("DeleteVolumePoolVolume() with HTTP 200 null = nil; want error")
		}
		if vol, err := mgr.UpdateVolumePoolVolumeIpAcls(ctx, name, nil); err == nil || vol != nil {
			t.Errorf("UpdateVolumePoolVolumeIpAcls() with HTTP 200 null = %v, %v; want nil and error", vol, err)
		}
		if vol, err := mgr.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateWarm, nil); err == nil || vol != nil {
			t.Errorf("UpdateVolumePoolVolumeState() with HTTP 200 null = %v, %v; want nil and error", vol, err)
		}
		if vol, err := mgr.UnfreezeVolumePoolVolume(ctx, name, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err == nil || vol != nil {
			t.Errorf("UnfreezeVolumePoolVolume() with HTTP 200 null = %v, %v; want nil and error", vol, err)
		}
	})

	t.Run("waitForVolumePoolOp_poll_null_body_surfaces_error", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		srv.opBodies = []string{"null"}
		mgr := newVolumePoolTestManager(t, srv.Server)
		mgr.volumePoolPoll.timeout = 50 * time.Millisecond

		_, err := mgr.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if status.Code(err) != codes.DeadlineExceeded || !strings.Contains(err.Error(), "nil response body") {
			t.Fatalf("UnfreezeVolumePoolVolume() error = %v, want DeadlineExceeded citing nil response body", err)
		}
	})

	t.Run("waitForVolumePoolOp_poll_null_then_done_recovers", func(t *testing.T) {
		srv := newVolumePoolUnfreezeServer(t)
		srv.unfreezeCode = http.StatusOK
		srv.unfreezeBody = fmt.Sprintf(`{"name": %q, "done": false}`, testUnfreezeOp)
		srv.opBodies = []string{"null", fmt.Sprintf(`{"name": %q, "done": true}`, testUnfreezeOp)}
		srv.getCode = http.StatusOK
		srv.getBody = fmt.Sprintf(`{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.5", "mountName": "vol_5"}}`, testUnfreezeVolume)
		mgr := newVolumePoolTestManager(t, srv.Server)

		got, err := mgr.UnfreezeVolumePoolVolume(context.Background(), testUnfreezeVolume, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
		if err != nil {
			t.Fatalf("UnfreezeVolumePoolVolume() unexpected error = %v", err)
		}
		if got == nil || got.IpAddress != "10.0.0.5" {
			t.Fatalf("UnfreezeVolumePoolVolume() = %+v, want mount point 10.0.0.5", got)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIsProdGlobalEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		basePath string
		want     bool
	}{
		{name: "prod_with_trailing_slash", basePath: "https://file.googleapis.com/", want: true},
		{name: "prod_without_trailing_slash", basePath: "https://file.googleapis.com", want: true},
		{name: "prod_uppercase_host", basePath: "HTTPS://FILE.GOOGLEAPIS.COM/", want: true},
		{name: "prod_explicit_https_port", basePath: "https://file.googleapis.com:443/", want: true},
		{name: "prod_http_scheme", basePath: "http://file.googleapis.com/", want: false},
		{name: "prod_custom_port", basePath: "https://file.googleapis.com:8443/", want: false},
		{name: "prod_with_subpath", basePath: "https://file.googleapis.com/custom/", want: false},
		{name: "prod_with_query", basePath: "https://file.googleapis.com/?alt=json", want: false},
		{name: "prod_with_empty_query", basePath: "https://file.googleapis.com/?", want: false},
		{name: "prod_with_userinfo", basePath: "https://user@file.googleapis.com/", want: false},
		{name: "mtls_endpoint", basePath: "https://file.mtls.googleapis.com/", want: false},
		{name: "explicit_regional_endpoint", basePath: "https://file.us-east4.rep.googleapis.com/", want: false},
		{name: "staging_endpoint", basePath: "https://staging-file.sandbox.googleapis.com/", want: false},
		{name: "test_endpoint", basePath: "https://test-file.sandbox.googleapis.com/", want: false},
		{name: "custom_universe_endpoint", basePath: "https://file.example.com/", want: false},
		{name: "local_httptest_server", basePath: "http://127.0.0.1:8080/", want: false},
		{name: "empty", basePath: "", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isProdGlobalEndpoint(tc.basePath); got != tc.want {
				t.Errorf("isProdGlobalEndpoint(%q) = %v, want %v", tc.basePath, got, tc.want)
			}
		})
	}
}

func TestVolumePoolRegion(t *testing.T) {
	cases := []struct {
		name         string
		resourceName string
		want         string
	}{
		{name: "parent_pool", resourceName: "projects/my-proj/locations/us-east4/volumePools/pool-1", want: "us-east4"},
		{name: "volume_resource", resourceName: "projects/my-proj/locations/europe-west15/volumePools/pool-1/volumes/vol-1", want: "europe-west15"},
		{name: "leading_slash", resourceName: "/projects/my-proj/locations/us-east4/volumePools/pool-1/volumes/vol-1", want: "us-east4"},
		{name: "three_token_region", resourceName: "projects/my-proj/locations/us-east-west1/volumePools/pool-1/volumes/vol-1", want: "us-east-west1"},
		{name: "empty_project_rejected", resourceName: "projects//locations/us-east4/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "empty_pool_rejected", resourceName: "projects/my-proj/locations/us-east4/volumePools/", want: ""},
		{name: "zonal_location_rejected", resourceName: "projects/my-proj/locations/us-east4-a/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "wildcard_location_rejected", resourceName: "projects/my-proj/locations/-/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "global_location_rejected", resourceName: "projects/my-proj/locations/global/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "non_volumepool_resource", resourceName: "projects/my-proj/locations/us-east4/instances/inst-1", want: ""},
		{name: "invalid_host_injection", resourceName: "projects/my-proj/locations/us-east4.evil/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "overlong_dns_label_rejected", resourceName: "projects/my-proj/locations/" + strings.Repeat("a", 60) + "-west1/volumePools/pool-1/volumes/vol-1", want: ""},
		{name: "short_path", resourceName: "projects/my-proj/locations/us-east4", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := volumePoolRegion(tc.resourceName); got != tc.want {
				t.Errorf("volumePoolRegion(%q) = %q, want %q", tc.resourceName, got, tc.want)
			}
		})
	}
}

func TestVolumePoolOperationRegion(t *testing.T) {
	cases := []struct {
		name   string
		opName string
		want   string
	}{
		{name: "regional_operation", opName: "projects/my-proj/locations/us-east4/operations/op-1", want: "us-east4"},
		{name: "leading_slash", opName: "/projects/my-proj/locations/europe-west1/operations/op-1", want: "europe-west1"},
		{name: "zonal_operation_rejected", opName: "projects/my-proj/locations/us-east4-a/operations/op-1", want: ""},
		{name: "empty_project_rejected", opName: "projects//locations/us-east4/operations/op-1", want: ""},
		{name: "empty_op_id_rejected", opName: "projects/my-proj/locations/us-east4/operations/", want: ""},
		{name: "non_operation_resource", opName: "projects/my-proj/locations/us-east4/volumePools/pool-1", want: ""},
		{name: "extra_segments_rejected", opName: "projects/my-proj/locations/us-east4/operations/op-1/extra", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := volumePoolOperationRegion(tc.opName); got != tc.want {
				t.Errorf("volumePoolOperationRegion(%q) = %q, want %q", tc.opName, got, tc.want)
			}
		})
	}
}

func TestVolumePoolRegionalEndpointRouting(t *testing.T) {
	cases := []struct {
		name            string
		primaryEndpoint string
		testEndpoint    string
		opts            []ServiceOption
		location        string
		wantHost        string
		wantBasePath    string
	}{
		{
			name:         "default_off_uses_global_endpoint",
			location:     "us-east4",
			wantHost:     "file.googleapis.com",
			wantBasePath: prodBasePath,
		},
		{
			name:         "nil_service_option_keeps_global_endpoint",
			opts:         []ServiceOption{nil},
			location:     "us-east4",
			wantHost:     "file.googleapis.com",
			wantBasePath: prodBasePath,
		},
		{
			name:         "enabled_default_prod_uses_regional_endpoint",
			opts:         []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:     "us-east4",
			wantHost:     "file.us-east4.rep.googleapis.com",
			wantBasePath: prodBasePath,
		},
		{
			name:         "enabled_with_nil_option_uses_regional_endpoint",
			opts:         []ServiceOption{nil, WithVolumePoolRegionalEndpoint()},
			location:     "us-east4",
			wantHost:     "file.us-east4.rep.googleapis.com",
			wantBasePath: prodBasePath,
		},
		{
			name:            "explicit_prod_primary_without_slash_uses_regional_endpoint",
			primaryEndpoint: "https://file.googleapis.com",
			opts:            []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:        "europe-west1",
			wantHost:        "file.europe-west1.rep.googleapis.com",
			wantBasePath:    "https://file.googleapis.com",
		},
		{
			name:            "explicit_prod_primary_with_slash_uses_regional_endpoint",
			primaryEndpoint: "https://file.googleapis.com/",
			opts:            []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:        "us-east-west1",
			wantHost:        "file.us-east-west1.rep.googleapis.com",
			wantBasePath:    "https://file.googleapis.com/",
		},
		{
			name:         "prod_test_endpoint_uses_regional_endpoint",
			testEndpoint: prodEndpoint,
			opts:         []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:     "us-central1",
			wantHost:     "file.us-central1.rep.googleapis.com",
			wantBasePath: prodBasePath,
		},
		{
			name:            "explicit_prod_primary_default_off_uses_global_endpoint",
			primaryEndpoint: "https://file.googleapis.com",
			location:        "us-east4",
			wantHost:        "file.googleapis.com",
			wantBasePath:    "https://file.googleapis.com",
		},
		{
			name:         "staging_endpoint_unchanged",
			testEndpoint: stagingEndpoint,
			opts:         []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:     "us-east4",
			wantHost:     "staging-file.sandbox.googleapis.com",
			wantBasePath: "https://staging-file.sandbox.googleapis.com/",
		},
		{
			name:         "test_endpoint_unchanged",
			testEndpoint: testEndpoint,
			opts:         []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:     "us-east4",
			wantHost:     "test-file.sandbox.googleapis.com",
			wantBasePath: "https://test-file.sandbox.googleapis.com/",
		},
		{
			name:            "custom_endpoint_unchanged",
			primaryEndpoint: "https://file.example.com",
			opts:            []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:        "europe-west9",
			wantHost:        "file.example.com",
			wantBasePath:    "https://file.example.com",
		},
		{
			name:            "mtls_endpoint_unchanged",
			primaryEndpoint: "https://file.mtls.googleapis.com",
			opts:            []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:        "us-east4",
			wantHost:        "file.mtls.googleapis.com",
			wantBasePath:    "https://file.mtls.googleapis.com",
		},
		{
			name:            "explicit_regional_override_unchanged",
			primaryEndpoint: "https://file.us-central1.rep.googleapis.com",
			opts:            []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:        "us-east4",
			wantHost:        "file.us-central1.rep.googleapis.com",
			wantBasePath:    "https://file.us-central1.rep.googleapis.com",
		},
		{
			name:         "zonal_location_falls_back_to_global",
			opts:         []ServiceOption{WithVolumePoolRegionalEndpoint()},
			location:     "us-east4-a",
			wantHost:     "file.googleapis.com",
			wantBasePath: prodBasePath,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parentPool := fmt.Sprintf("projects/test-proj/locations/%s/volumePools/pool-1", tc.location)
			volName := parentPool + "/volumes/vol-1"
			opName := fmt.Sprintf("projects/test-proj/locations/%s/operations/op-1", tc.location)

			var gotURLs []string
			httpClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotURLs = append(gotURLs, r.URL.String())
					body := fmt.Sprintf(`{"name": %q, "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_1"}, "state": "HOT", "quotaMib": "1024"}`, volName)
					statusCode := http.StatusOK
					switch {
					case r.Method == http.MethodDelete:
						body = ""
						statusCode = http.StatusNoContent
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze"):
						body = fmt.Sprintf(`{"name": %q, "done": false}`, opName)
					case r.Method == http.MethodGet && r.URL.Path == "/v1beta1/"+opName:
						body = fmt.Sprintf(`{"name": %q, "done": true}`, opName)
					}
					return &http.Response{
						StatusCode: statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}

			opts := append(slices.Clone(tc.opts), withVolumePoolPollOpts(volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second}))
			svc, err := NewGCFSService("test", httpClient, tc.primaryEndpoint, tc.testEndpoint, opts...)
			if err != nil {
				t.Fatalf("NewGCFSService(%q, %q) failed: %v", tc.primaryEndpoint, tc.testEndpoint, err)
			}

			ctx := t.Context()
			if _, err := svc.CreateVolumePoolVolume(ctx, parentPool, "vol-1", 1024); err != nil {
				t.Fatalf("CreateVolumePoolVolume(%q) failed: %v", parentPool, err)
			}
			if _, err := svc.GetVolumePoolVolume(ctx, volName); err != nil {
				t.Fatalf("GetVolumePoolVolume(%q) failed: %v", volName, err)
			}
			if _, err := svc.UpdateVolumePoolVolumeIpAcls(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err != nil {
				t.Fatalf("UpdateVolumePoolVolumeIpAcls(%q) failed: %v", volName, err)
			}
			if _, err := svc.UpdateVolumePoolVolumeState(ctx, volName, VolumePoolVolumeStateWarm, nil); err != nil {
				t.Fatalf("UpdateVolumePoolVolumeState(%q) failed: %v", volName, err)
			}
			if _, err := svc.UnfreezeVolumePoolVolume(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL}); err != nil {
				t.Fatalf("UnfreezeVolumePoolVolume(%q) failed: %v", volName, err)
			}
			if err := svc.DeleteVolumePoolVolume(ctx, volName); err != nil {
				t.Fatalf("DeleteVolumePoolVolume(%q) failed: %v", volName, err)
			}

			wantURLs := []string{
				fmt.Sprintf("https://%s/v1beta1/%s/volumes?alt=json&prettyPrint=false&volumeId=vol-1", tc.wantHost, parentPool),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false", tc.wantHost, volName),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false&updateMask=ipAcls", tc.wantHost, volName),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false&updateMask=state%%2CipAcls", tc.wantHost, volName),
				fmt.Sprintf("https://%s/v1beta1/%s:unfreeze?alt=json&prettyPrint=false", tc.wantHost, volName),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false", tc.wantHost, opName),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false", tc.wantHost, volName),
				fmt.Sprintf("https://%s/v1beta1/%s?alt=json&prettyPrint=false", tc.wantHost, volName),
			}
			if diff := cmp.Diff(wantURLs, gotURLs); diff != "" {
				t.Errorf("VolumePool request URLs mismatch (-want +got):\n%s", diff)
			}

			// Verify non-VolumePool services retain the configured base endpoint.
			mgr := svc.(*gcfsServiceManager)
			if got := mgr.fileService.BasePath; got != tc.wantBasePath {
				t.Errorf("fileService.BasePath = %q, want %q", got, tc.wantBasePath)
			}
			if got := mgr.fileMultishareService.BasePath; got != tc.wantBasePath {
				t.Errorf("fileMultishareService.BasePath = %q, want %q", got, tc.wantBasePath)
			}
		})
	}
}

func TestVolumePoolRegionalEndpointPerRequestRouting(t *testing.T) {
	var mu sync.Mutex
	var gotReqs []string
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			gotReqs = append(gotReqs, r.Method+" "+r.URL.Host)
			mu.Unlock()
			statusCode := http.StatusOK
			body := `{"name": "vol", "state": "HOT", "quotaMib": "1024"}`
			if r.Method == http.MethodDelete {
				statusCode = http.StatusNoContent
				body = ""
			}
			return &http.Response{
				StatusCode: statusCode,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}

	svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
	if err != nil {
		t.Fatalf("NewGCFSService failed: %v", err)
	}

	mgr := svc.(*gcfsServiceManager)
	cachedRegionKeys := func() []string {
		mgr.regionalFileServicesMu.Lock()
		defer mgr.regionalFileServicesMu.Unlock()
		return slices.Sorted(maps.Keys(mgr.regionalFileServices))
	}
	cachedRegionPtr := func(region string) *filev1beta1.Service {
		mgr.regionalFileServicesMu.Lock()
		defer mgr.regionalFileServicesMu.Unlock()
		el := mgr.regionalFileServices[region]
		if el == nil {
			return nil
		}
		return el.Value.(*regionalFileServiceEntry).svc
	}

	ctx := t.Context()
	for _, loc := range []string{"us-east4", "europe-west1", "us-east4", "us-east4-a"} {
		volName := fmt.Sprintf("projects/test-proj/locations/%s/volumePools/pool-1/volumes/vol-1", loc)
		if _, err := svc.GetVolumePoolVolume(ctx, volName); err != nil {
			t.Fatalf("GetVolumePoolVolume(%q) failed: %v", volName, err)
		}
	}

	wantSeqReqs := []string{
		"GET file.us-east4.rep.googleapis.com",
		"GET file.europe-west1.rep.googleapis.com",
		"GET file.us-east4.rep.googleapis.com",
		"GET file.googleapis.com",
	}
	if diff := cmp.Diff(wantSeqReqs, gotReqs); diff != "" {
		t.Errorf("sequential per-request (method, host) mismatch (-want +got):\n%s", diff)
	}

	// Verify per-region clients are cached and capture pointers before concurrent calls.
	if diff := cmp.Diff([]string{"europe-west1", "us-east4"}, cachedRegionKeys()); diff != "" {
		t.Errorf("cached regional clients mismatch (-want +got):\n%s", diff)
	}
	usEast4Ptr := cachedRegionPtr("us-east4")
	europeWest1Ptr := cachedRegionPtr("europe-west1")
	if usEast4Ptr == nil || europeWest1Ptr == nil || usEast4Ptr == europeWest1Ptr {
		t.Fatalf("expected distinct non-nil cached clients for us-east4 (%p) and europe-west1 (%p)", usEast4Ptr, europeWest1Ptr)
	}

	// Reset captured requests and verify concurrent per-region routing, (method, host),
	// and cached client pointer reuse under -race.
	mu.Lock()
	gotReqs = nil
	mu.Unlock()

	type concurrentCall struct {
		location string
		call     func(volName string) error
	}
	calls := []concurrentCall{
		{
			location: "us-central1",
			call: func(volName string) error {
				_, err := svc.GetVolumePoolVolume(ctx, volName)
				return err
			},
		},
		{
			location: "us-central1",
			call: func(volName string) error {
				_, err := svc.UpdateVolumePoolVolumeIpAcls(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
				return err
			},
		},
		{
			location: "asia-east1",
			call: func(volName string) error {
				_, err := svc.GetVolumePoolVolume(ctx, volName)
				return err
			},
		},
		{
			location: "us-east4",
			call: func(volName string) error {
				return svc.DeleteVolumePoolVolume(ctx, volName)
			},
		},
		{
			location: "us-east4-a",
			call: func(volName string) error {
				_, err := svc.GetVolumePoolVolume(ctx, volName)
				return err
			},
		},
	}

	var wg sync.WaitGroup
	for _, c := range calls {
		wg.Add(1)
		go func(c concurrentCall) {
			defer wg.Done()
			volName := fmt.Sprintf("projects/test-proj/locations/%s/volumePools/pool-1/volumes/vol-1", c.location)
			if err := c.call(volName); err != nil {
				t.Errorf("concurrent VolumePool call (%q) failed: %v", volName, err)
			}
		}(c)
	}
	wg.Wait()

	mu.Lock()
	concurrentReqs := slices.Clone(gotReqs)
	mu.Unlock()
	slices.Sort(concurrentReqs)
	wantConcurrentReqs := []string{
		"DELETE file.us-east4.rep.googleapis.com",
		"GET file.asia-east1.rep.googleapis.com",
		"GET file.googleapis.com",
		"GET file.us-central1.rep.googleapis.com",
		"PATCH file.us-central1.rep.googleapis.com",
	}
	if diff := cmp.Diff(wantConcurrentReqs, concurrentReqs); diff != "" {
		t.Errorf("concurrent per-request (method, host) mismatch (-want +got):\n%s", diff)
	}

	wantCachedRegions := []string{"asia-east1", "europe-west1", "us-central1", "us-east4"}
	if diff := cmp.Diff(wantCachedRegions, cachedRegionKeys()); diff != "" {
		t.Errorf("cached regional clients after concurrent requests mismatch (-want +got):\n%s", diff)
	}
	if got := cachedRegionPtr("us-east4"); got != usEast4Ptr {
		t.Errorf("us-east4 cached client pointer changed from %p to %p", usEast4Ptr, got)
	}
	if got := cachedRegionPtr("europe-west1"); got != europeWest1Ptr {
		t.Errorf("europe-west1 cached client pointer changed from %p to %p", europeWest1Ptr, got)
	}
	usCentral1Ptr := cachedRegionPtr("us-central1")
	if usCentral1Ptr == nil {
		t.Fatalf("expected non-nil cached client for us-central1")
	}
	gotCentral1, err := mgr.regionalFileService("us-central1")
	if err != nil {
		t.Fatalf("regionalFileService(us-central1) failed: %v", err)
	}
	if gotCentral1 != usCentral1Ptr {
		t.Errorf("regionalFileService(us-central1) returned %p, want reused pointer %p", gotCentral1, usCentral1Ptr)
	}
}

func TestVolumePoolRegionalClientCacheBoundedLRU(t *testing.T) {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"name": "vol", "state": "HOT"}`)),
			}, nil
		}),
	}

	svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
	if err != nil {
		t.Fatalf("NewGCFSService failed: %v", err)
	}
	mgr := svc.(*gcfsServiceManager)
	ctx := t.Context()

	getVol := func(region string) {
		t.Helper()
		volName := fmt.Sprintf("projects/test-proj/locations/%s/volumePools/pool-1/volumes/vol-1", region)
		if _, err := svc.GetVolumePoolVolume(ctx, volName); err != nil {
			t.Fatalf("GetVolumePoolVolume(%q) failed: %v", volName, err)
		}
	}

	// Populate hot region first and record its client pointer.
	getVol("us-east4")
	mgr.regionalFileServicesMu.Lock()
	hotPtr := mgr.regionalFileServices["us-east4"].Value.(*regionalFileServiceEntry).svc
	mgr.regionalFileServicesMu.Unlock()

	// Fill the remaining cache capacity with bogus pattern-matching regions.
	for i := 1; i < maxRegionalFileServices; i++ {
		getVol(fmt.Sprintf("fake-region%d", i))
	}
	mgr.regionalFileServicesMu.Lock()
	if len(mgr.regionalFileServices) != maxRegionalFileServices || mgr.regionalFileServicesOrder.Len() != maxRegionalFileServices {
		t.Fatalf("cache size = (%d, %d), want (%d, %d)", len(mgr.regionalFileServices), mgr.regionalFileServicesOrder.Len(), maxRegionalFileServices, maxRegionalFileServices)
	}
	mgr.regionalFileServicesMu.Unlock()

	// Re-access hot region so LRU promotes it to the front.
	getVol("us-east4")

	// Insert another full batch of bogus regions; hot region must stay cached
	// with the same pointer while older untouched bogus regions are evicted.
	for i := maxRegionalFileServices; i < 2*maxRegionalFileServices-1; i++ {
		getVol(fmt.Sprintf("fake-region%d", i))
		mgr.regionalFileServicesMu.Lock()
		mapLen := len(mgr.regionalFileServices)
		listLen := mgr.regionalFileServicesOrder.Len()
		mgr.regionalFileServicesMu.Unlock()
		if mapLen > maxRegionalFileServices || listLen > maxRegionalFileServices || mapLen != listLen {
			t.Fatalf("cache exceeded cap after insert %d: map=%d list=%d cap=%d", i, mapLen, listLen, maxRegionalFileServices)
		}
	}

	mgr.regionalFileServicesMu.Lock()
	hotEl, hotOK := mgr.regionalFileServices["us-east4"]
	_, oldestBogusOK := mgr.regionalFileServices["fake-region1"]
	mapLen := len(mgr.regionalFileServices)
	listLen := mgr.regionalFileServicesOrder.Len()
	mgr.regionalFileServicesMu.Unlock()

	if mapLen != maxRegionalFileServices || listLen != maxRegionalFileServices {
		t.Errorf("final cache size = (%d, %d), want (%d, %d)", mapLen, listLen, maxRegionalFileServices, maxRegionalFileServices)
	}
	if !hotOK || hotEl.Value.(*regionalFileServiceEntry).svc != hotPtr {
		t.Errorf("expected hot region us-east4 to stay cached with pointer %p (present=%v)", hotPtr, hotOK)
	}
	if oldestBogusOK {
		t.Errorf("expected oldest untouched region fake-region1 to be evicted")
	}

	// Verify concurrent insertions past the cap remain bounded and race-free.
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			region := fmt.Sprintf("conc-region%d", n)
			volName := fmt.Sprintf("projects/test-proj/locations/%s/volumePools/pool-1/volumes/vol-1", region)
			if _, err := svc.GetVolumePoolVolume(ctx, volName); err != nil {
				t.Errorf("concurrent GetVolumePoolVolume(%q) failed: %v", region, err)
			}
		}(i)
	}
	wg.Wait()

	mgr.regionalFileServicesMu.Lock()
	finalMapLen := len(mgr.regionalFileServices)
	finalListLen := mgr.regionalFileServicesOrder.Len()
	mgr.regionalFileServicesMu.Unlock()
	if finalMapLen > maxRegionalFileServices || finalListLen > maxRegionalFileServices || finalMapLen != finalListLen {
		t.Errorf("post-concurrent cache size = (%d, %d), want equal and <= %d", finalMapLen, finalListLen, maxRegionalFileServices)
	}
}

func TestVolumePoolRegionalEndpointTransportErrorNoFallback(t *testing.T) {
	const (
		parentPool   = "projects/test-proj/locations/us-east4/volumePools/pool-1"
		volName      = parentPool + "/volumes/vol-1"
		opName       = "projects/test-proj/locations/us-east4/operations/op-1"
		wantHost     = "file.us-east4.rep.googleapis.com"
		wantFlagHint = "--feature-volume-pool-regional-endpoint"
	)

	t.Run("transport_error_wraps_host_and_flag_across_all_6_rpcs_with_zero_global_fallback", func(t *testing.T) {
		dialErr := errors.New("dial tcp 199.36.153.8:443: i/o timeout")
		var mu sync.Mutex
		var gotHosts []string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				gotHosts = append(gotHosts, r.URL.Host)
				mu.Unlock()
				return nil, dialErr
			}),
		}

		svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
		if err != nil {
			t.Fatalf("NewGCFSService failed: %v", err)
		}
		ctx := t.Context()

		rpcs := []struct {
			name string
			call func() error
		}{
			{
				name: "CreateVolumePoolVolume",
				call: func() error {
					_, err := svc.CreateVolumePoolVolume(ctx, parentPool, "vol-1", 1024)
					return err
				},
			},
			{
				name: "GetVolumePoolVolume",
				call: func() error {
					_, err := svc.GetVolumePoolVolume(ctx, volName)
					return err
				},
			},
			{
				name: "DeleteVolumePoolVolume",
				call: func() error {
					return svc.DeleteVolumePoolVolume(ctx, volName)
				},
			},
			{
				name: "UpdateVolumePoolVolumeIpAcls",
				call: func() error {
					_, err := svc.UpdateVolumePoolVolumeIpAcls(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
					return err
				},
			},
			{
				name: "UpdateVolumePoolVolumeState",
				call: func() error {
					_, err := svc.UpdateVolumePoolVolumeState(ctx, volName, VolumePoolVolumeStateWarm, nil)
					return err
				},
			},
			{
				name: "UnfreezeVolumePoolVolume",
				call: func() error {
					_, err := svc.UnfreezeVolumePoolVolume(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
					return err
				},
			},
		}

		for _, tc := range rpcs {
			t.Run(tc.name, func(t *testing.T) {
				mu.Lock()
				gotHosts = nil
				mu.Unlock()

				err := tc.call()
				if err == nil {
					t.Fatalf("%s succeeded, want transport error", tc.name)
				}
				if !strings.Contains(err.Error(), wantHost) || !strings.Contains(err.Error(), wantFlagHint) {
					t.Errorf("%s error = %q, want both %q and %q", tc.name, err.Error(), wantHost, wantFlagHint)
				}
				var urlErr *url.Error
				if !errors.As(err, &urlErr) {
					t.Errorf("%s error = %v, want wrapped *url.Error", tc.name, err)
				}
				if !errors.Is(err, dialErr) {
					t.Errorf("%s error = %v, want errors.Is(dialErr) == true", tc.name, err)
				}
				if status.Code(StatusError(err)) != codes.Internal {
					t.Errorf("%s StatusError code = %v, want Internal", tc.name, status.Code(StatusError(err)))
				}
				if diff := cmp.Diff([]string{wantHost}, gotHosts); diff != "" {
					t.Errorf("%s hosts mismatch (must not fall back to file.googleapis.com) (-want +got):\n%s", tc.name, diff)
				}
			})
		}
	})

	t.Run("blackhole_deadline_exceeded_and_canceled_preserve_context_errors", func(t *testing.T) {
		var mu sync.Mutex
		var gotHosts []string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				gotHosts = append(gotHosts, r.URL.Host)
				mu.Unlock()
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		}

		svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
		if err != nil {
			t.Fatalf("NewGCFSService failed: %v", err)
		}

		deadlineCtx, cancelDeadline := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancelDeadline()
		_, err = svc.GetVolumePoolVolume(deadlineCtx, volName)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("GetVolumePoolVolume(timeout) error = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
		if status.Code(StatusError(err)) != codes.DeadlineExceeded {
			t.Errorf("StatusError(timeout) code = %v, want DeadlineExceeded", status.Code(StatusError(err)))
		}
		if !strings.Contains(err.Error(), wantHost) || !strings.Contains(err.Error(), wantFlagHint) {
			t.Errorf("timeout error = %q, want both %q and %q", err.Error(), wantHost, wantFlagHint)
		}

		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = svc.GetVolumePoolVolume(cancelCtx, volName)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GetVolumePoolVolume(canceled) error = %v, want errors.Is(context.Canceled)", err)
		}
		if status.Code(StatusError(err)) != codes.Canceled {
			t.Errorf("StatusError(canceled) code = %v, want Canceled", status.Code(StatusError(err)))
		}
		if !strings.Contains(err.Error(), wantHost) || !strings.Contains(err.Error(), wantFlagHint) {
			t.Errorf("canceled error = %q, want both %q and %q", err.Error(), wantHost, wantFlagHint)
		}

		for _, h := range gotHosts {
			if h != wantHost {
				t.Errorf("unexpected host %q (must not fall back to file.googleapis.com)", h)
			}
		}
	})

	t.Run("googleapi_error_not_wrapped_and_no_global_fallback", func(t *testing.T) {
		var gotHosts []string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotHosts = append(gotHosts, r.URL.Host)
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found").Body)),
				}, nil
			}),
		}

		svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint())
		if err != nil {
			t.Fatalf("NewGCFSService failed: %v", err)
		}
		_, err = svc.GetVolumePoolVolume(t.Context(), volName)
		if !IsHTTPNotFoundErr(err) {
			t.Fatalf("GetVolumePoolVolume() error = %v, want IsHTTPNotFoundErr == true", err)
		}
		if strings.Contains(err.Error(), wantFlagHint) {
			t.Errorf("*googleapi.Error should not be wrapped with %q, got %q", wantFlagHint, err.Error())
		}
		if diff := cmp.Diff([]string{wantHost}, gotHosts); diff != "" {
			t.Errorf("hosts mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("waitForVolumePoolOp_regional_poll_errors_wrap_host_without_fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			pollBehavior  string
			pollOpts      volumePoolPollOpts
			ctxTimeout    time.Duration
			cancelOnPoll  bool
			wantCode      codes.Code
			wantHostInErr bool
			wantMinPolls  int
		}{
			{
				name:          "transport_error_retries_and_preserves_host_hint",
				pollBehavior:  "transport_err",
				pollOpts:      volumePoolPollOpts{interval: time.Millisecond, timeout: 40 * time.Millisecond, requestTimeout: time.Second},
				wantCode:      codes.DeadlineExceeded,
				wantHostInErr: true,
				wantMinPolls:  2,
			},
			{
				name:          "per_poll_blackhole_timeout_retries_and_preserves_host_hint",
				pollBehavior:  "blackhole",
				pollOpts:      volumePoolPollOpts{interval: time.Millisecond, timeout: 60 * time.Millisecond, requestTimeout: 10 * time.Millisecond},
				wantCode:      codes.DeadlineExceeded,
				wantHostInErr: true,
				wantMinPolls:  2,
			},
			{
				name:          "outer_ctx_deadline_on_first_blackhole_poll_preserves_host_hint",
				pollBehavior:  "blackhole",
				pollOpts:      volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second, requestTimeout: 5 * time.Second},
				ctxTimeout:    20 * time.Millisecond,
				wantCode:      codes.DeadlineExceeded,
				wantHostInErr: true,
				wantMinPolls:  1,
			},
			{
				name:          "ctx_canceled_on_poll_returns_canceled",
				pollBehavior:  "blackhole",
				pollOpts:      volumePoolPollOpts{interval: time.Millisecond, timeout: 5 * time.Second, requestTimeout: 5 * time.Second},
				cancelOnPoll:  true,
				wantCode:      codes.Canceled,
				wantHostInErr: false,
				wantMinPolls:  1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var pollHosts []string
				ctx := t.Context()
				var cancel context.CancelFunc
				if tc.ctxTimeout > 0 {
					ctx, cancel = context.WithTimeout(ctx, tc.ctxTimeout)
					defer cancel()
				} else if tc.cancelOnPoll {
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
				}

				httpClient := &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":unfreeze") {
							if r.URL.Host != wantHost {
								t.Errorf("unfreeze host = %q, want %q", r.URL.Host, wantHost)
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"name": %q, "done": false}`, opName))),
							}, nil
						}
						mu.Lock()
						pollHosts = append(pollHosts, r.URL.Host)
						mu.Unlock()
						if tc.cancelOnPoll {
							cancel()
						}
						switch tc.pollBehavior {
						case "transport_err":
							return nil, errors.New("connection reset by peer")
						case "blackhole":
							<-r.Context().Done()
							return nil, r.Context().Err()
						default:
							t.Fatalf("unknown pollBehavior %q", tc.pollBehavior)
							return nil, nil
						}
					}),
				}

				svc, err := NewGCFSService("test", httpClient, "", "", WithVolumePoolRegionalEndpoint(), withVolumePoolPollOpts(tc.pollOpts))
				if err != nil {
					t.Fatalf("NewGCFSService failed: %v", err)
				}
				_, err = svc.UnfreezeVolumePoolVolume(ctx, volName, []VolumePoolNfsExportOptions{testVolumePoolNodeACL})
				if status.Code(err) != tc.wantCode {
					t.Fatalf("UnfreezeVolumePoolVolume() code = %v (err=%v), want %v", status.Code(err), err, tc.wantCode)
				}
				if tc.wantHostInErr && (!strings.Contains(err.Error(), wantHost) || !strings.Contains(err.Error(), wantFlagHint)) {
					t.Errorf("UnfreezeVolumePoolVolume() error = %q, want both %q and %q", err.Error(), wantHost, wantFlagHint)
				}
				mu.Lock()
				hosts := slices.Clone(pollHosts)
				mu.Unlock()
				if len(hosts) < tc.wantMinPolls {
					t.Errorf("poll count = %d, want >= %d", len(hosts), tc.wantMinPolls)
				}
				for _, h := range hosts {
					if h != wantHost {
						t.Errorf("poll host = %q, want %q (no fallback to file.googleapis.com)", h, wantHost)
					}
				}
			})
		}
	})

	t.Run("isTransientVolumePoolPollError_intact_after_regional_wrapping", func(t *testing.T) {
		urlErr := &url.Error{Op: "Get", URL: "https://" + wantHost + "/v1beta1/" + opName, Err: errors.New("connection refused")}
		if !isTransientVolumePoolPollError(wrapRegionalVolumePoolErr(wantHost, urlErr)) {
			t.Errorf("wrapped *url.Error should remain transient")
		}
		if isTransientVolumePoolPollError(wrapRegionalVolumePoolErr(wantHost, context.Canceled)) {
			t.Errorf("wrapped context.Canceled should remain non-transient")
		}
		if isTransientVolumePoolPollError(wrapRegionalVolumePoolErr(wantHost, context.DeadlineExceeded)) {
			t.Errorf("wrapped bare context.DeadlineExceeded should remain non-transient")
		}
	})
}
