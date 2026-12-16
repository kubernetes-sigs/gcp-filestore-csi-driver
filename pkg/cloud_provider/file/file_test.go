package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	filev1beta1 "google.golang.org/api/file/v1beta1"
	"google.golang.org/api/option"

	"github.com/google/go-cmp/cmp"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
					if want := `{"description":"Provisioned by GCP Filestore CSI driver"}`; string(raw) != want {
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
			fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("failed to create service client: %v", err)
			}
			fileService.BasePath = server.URL + "/"

			manager := &gcfsServiceManager{
				fileService: fileService,
				httpClient:  server.Client(),
			}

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
	}{
		{
			testName:     "successful release",
			responseCode: http.StatusOK,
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
			fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("failed to create service client: %v", err)
			}
			fileService.BasePath = server.URL + "/"

			manager := &gcfsServiceManager{
				fileService: fileService,
				httpClient:  server.Client(),
			}

			err = manager.DeleteVolumePoolVolume(ctx, name)
			if tc.expectErr {
				if err == nil {
					t.Errorf("expected error, got nil")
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
			fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("failed to create service client: %v", err)
			}
			fileService.BasePath = server.URL + "/"
			manager := &gcfsServiceManager{
				fileService: fileService,
				httpClient:  server.Client(),
			}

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
			fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatalf("failed to create service client: %v", err)
			}
			fileService.BasePath = server.URL + "/"
			manager := &gcfsServiceManager{
				fileService: fileService,
				httpClient:  server.Client(),
			}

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
	fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("failed to create service client: %v", err)
	}
	fileService.BasePath = server.URL + "/"
	manager := &gcfsServiceManager{fileService: fileService, httpClient: server.Client()}

	if _, err := manager.GetVolumePoolVolume(ctx, parentPool+"/volumes/?x#y"); !IsHTTPNotFoundErr(err) {
		t.Fatalf("GetVolumePoolVolume error = %v, want HTTP 404", err)
	}
	if want := "/v1beta1/" + parentPool + "/volumes/%3Fx%23y"; gotPath != want || gotRawQuery != "" {
		t.Errorf("GET path %q query %q, want %q and no query", gotPath, gotRawQuery, want)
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
	if want := "/v1beta1/" + parentPool + "%3Fz/volumes"; gotPath != want || gotRawQuery != "volumeId=vol-1" {
		t.Errorf("POST path %q query %q, want %q and only volumeId", gotPath, gotRawQuery, want)
	}
	// DeleteVolumePoolVolume returns HTTP 404 as an error.
	if err := manager.DeleteVolumePoolVolume(ctx, parentPool+"/volumes/?x#y"); !IsHTTPNotFoundErr(err) {
		t.Fatalf("DeleteVolumePoolVolume error = %v, want HTTP 404", err)
	}
	if want := "/v1beta1/" + parentPool + "/volumes/%3Fx%23y"; gotPath != want || gotRawQuery != "" {
		t.Errorf("DELETE path %q query %q, want %q and no query", gotPath, gotRawQuery, want)
	}
	if _, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, parentPool+"/volumes/?x#y", nil); !IsHTTPNotFoundErr(err) {
		t.Fatalf("UpdateVolumePoolVolumeIpAcls error = %v, want HTTP 404", err)
	}
	if want := "/v1beta1/" + parentPool + "/volumes/%3Fx%23y"; gotPath != want || gotRawQuery != "updateMask=ipAcls" {
		t.Errorf("PATCH path %q query %q, want %q and only updateMask=ipAcls", gotPath, gotRawQuery, want)
	}
}

// TestVolumePoolUnexpectedSuccessStatus checks that a 2xx status that a call
// doesn't expect is an error, never a nil volume with a nil error.
func TestVolumePoolUnexpectedSuccessStatus(t *testing.T) {
	const name = "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-1"
	for _, code := range []int{http.StatusAccepted, http.StatusNoContent, http.StatusPartialContent} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		ctx := context.Background()
		fileService, err := filev1beta1.NewService(ctx, option.WithHTTPClient(server.Client()))
		if err != nil {
			t.Fatalf("failed to create service client: %v", err)
		}
		fileService.BasePath = server.URL + "/"
		manager := &gcfsServiceManager{fileService: fileService, httpClient: server.Client()}
		if vol, err := manager.GetVolumePoolVolume(ctx, name); err == nil || vol != nil {
			t.Errorf("GetVolumePoolVolume with HTTP %d = %v, %v; want nil and an error", code, vol, err)
		}
		if vol, err := manager.CreateVolumePoolVolume(ctx, "projects/test-project/locations/us-central1/volumePools/test-pool", "vol-1", 0); err == nil || vol != nil {
			t.Errorf("CreateVolumePoolVolume with HTTP %d = %v, %v; want nil and an error", code, vol, err)
		}
		if vol, err := manager.UpdateVolumePoolVolumeIpAcls(ctx, name, nil); err == nil || vol != nil {
			t.Errorf("UpdateVolumePoolVolumeIpAcls with HTTP %d = %v, %v; want nil and an error", code, vol, err)
		}
		// HTTP 204 is a valid response to a delete.
		if code != http.StatusNoContent {
			if err := manager.DeleteVolumePoolVolume(ctx, name); err == nil {
				t.Errorf("DeleteVolumePoolVolume with HTTP %d succeeded, want an error", code)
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
// requests to server.
func newVolumePoolTestManager(t *testing.T, server *httptest.Server) *gcfsServiceManager {
	t.Helper()
	fileService, err := filev1beta1.NewService(context.Background(), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("failed to create service client: %v", err)
	}
	fileService.BasePath = server.URL + "/"
	return &gcfsServiceManager{fileService: fileService, httpClient: server.Client()}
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
			wantBodyACLs: `[{"ipRanges":["10.128.0.11"],"accessMode":"READ_WRITE","squashMode":"NO_ROOT_SQUASH"}]`,
			want:         &PoolVolume{Name: name, IpAddress: "10.0.0.2", MountName: "vol_123", State: VolumePoolVolumeStateHot, QuotaMib: 1024, IpAcls: []VolumePoolNfsExportOptions{nodeACL}},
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
			wantBodyACLs: `[{"ipRanges":["10.128.0.11"],"accessMode":"READ_WRITE","squashMode":"NO_ROOT_SQUASH"}]`,
			wantErr:      IsFailedPreconditionErr,
		},
		{
			name:         "volume does not exist",
			acls:         []VolumePoolNfsExportOptions{nodeACL},
			responseCode: http.StatusNotFound,
			responseBody: FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "volume not found").Body,
			wantBodyACLs: `[{"ipRanges":["10.128.0.11"],"accessMode":"READ_WRITE","squashMode":"NO_ROOT_SQUASH"}]`,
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
// read, so that publishing writes back the entries that it keeps unchanged.
func TestGetVolumePoolVolume_IpAcls(t *testing.T) {
	name := "projects/test-project/locations/us-central1/volumePools/test-pool/volumes/vol-123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"name": %q, "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_123"},
			"ipAcls": [{"ipRanges": ["10.128.0.11/32"], "accessMode": "READ_ONLY", "squashMode": "ROOT_SQUASH", "anonUid": "1000", "anonGid": "2000", "securityFlavors": ["AUTH_SYS"], "network": "default"}]}`, name)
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

func TestEscapeResourceName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "valid volume name", input: "projects/p1/locations/us-central1/volumePools/pool-1/volumes/vol-1", want: "projects/p1/locations/us-central1/volumePools/pool-1/volumes/vol-1"},
		{name: "escapes special non-control chars", input: "projects/p1/locations/us-central1/volumePools/pool?1", want: "projects/p1/locations/us-central1/volumePools/pool%3F1"},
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
			got, err := escapeResourceName(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("escapeResourceName(%q) = %q, %v; wantErr %v", tc.input, got, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("escapeResourceName(%q) = %q, want %q", tc.input, got, tc.want)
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
	if requests != 0 {
		t.Errorf("server received %d requests for invalid resource names, want 0", requests)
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
}
