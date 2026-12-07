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

package compute

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

func writeComputeNotFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 404, "message": "not found", "errors": []map[string]string{{"reason": "notFound"}}}})
}

func TestComputeServiceManager_AddressAndForwardingRule(t *testing.T) {
	ctx := context.Background()
	var addr *computev1.Address
	var fr *computev1.ForwardingRule
	var insertAddrReq *computev1.Address
	var insertFRReq *computev1.ForwardingRule
	resName := PSCEndpointResourceName("proj", "us-central1", "pvc-1")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/addresses/"+resName):
			if addr == nil {
				writeComputeNotFound(w)
				return
			}
			_ = json.NewEncoder(w).Encode(addr)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/addresses"):
			var req computev1.Address
			_ = json.NewDecoder(r.Body).Decode(&req)
			insertAddrReq = &req
			addr = &computev1.Address{Name: req.Name, Address: "10.0.1.5", SelfLink: "https://compute.googleapis.com/compute/v1/projects/proj/regions/us-central1/addresses/" + req.Name, Subnetwork: req.Subnetwork, Description: req.Description}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-create", Status: "DONE"})
		case r.Method == http.MethodDelete && strings.HasSuffix(p, "/addresses/"+resName):
			addr = nil
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-del", Status: "DONE"})
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/forwardingRules/"+resName):
			if fr == nil {
				writeComputeNotFound(w)
				return
			}
			_ = json.NewEncoder(w).Encode(fr)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/forwardingRules"):
			var req computev1.ForwardingRule
			_ = json.NewDecoder(r.Body).Decode(&req)
			insertFRReq = &req
			fr = &computev1.ForwardingRule{Name: req.Name, IPAddress: "10.0.1.5", Target: req.Target, Subnetwork: req.Subnetwork, Network: req.Network, Description: req.Description, PscConnectionId: 987654321, PscConnectionStatus: ForwardingRuleStatusAccepted}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-fr-create", Status: "DONE"})
		case r.Method == http.MethodDelete && strings.HasSuffix(p, "/forwardingRules/"+resName):
			fr = nil
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-fr-del", Status: "DONE"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	svc, err := NewComputeService("test", ts.Client(), ts.URL+"/")
	if err != nil {
		t.Fatalf("NewComputeService failed: %v", err)
	}
	owner := BuildPSCOwnershipDescription("filestore.csi.storage.gke.io", "proj", "us-central1", "pvc-1")
	addrSpec := AddressSpec{Project: "proj", Region: "us-central1", Name: resName, Subnetwork: "projects/proj/regions/us-central1/subnetworks/default", Owner: owner}
	gotAddr, err := svc.GetOrCreateAddress(ctx, addrSpec)
	if err != nil || gotAddr.IP != "10.0.1.5" || insertAddrReq.AddressType != "INTERNAL" || insertAddrReq.Purpose != "GCE_ENDPOINT" || len(insertAddrReq.Labels) != 0 {
		t.Fatalf("GetOrCreateAddress = (%+v, %v), req=%+v", gotAddr, err, insertAddrReq)
	}
	if gotAddr2, err := svc.GetOrCreateAddress(ctx, addrSpec); err != nil || gotAddr2.IP != gotAddr.IP {
		t.Fatalf("idempotent GetOrCreateAddress = (%+v, %v)", gotAddr2, err)
	}
	frSpec := PSCForwardingRuleSpec{Project: "proj", Region: "us-central1", Name: resName, Address: gotAddr.SelfLink, TargetServiceAttachment: "projects/producer/regions/us-central1/serviceAttachments/sa-1", Network: "projects/proj/global/networks/default", Owner: owner}
	gotFR, err := svc.GetOrCreatePSCForwardingRule(ctx, frSpec)
	if err != nil || gotFR.PscConnectionID != "987654321" || gotFR.PscConnectionStatus != ForwardingRuleStatusAccepted || insertFRReq.LoadBalancingScheme != "" || len(insertFRReq.Labels) != 0 || insertFRReq.Subnetwork != "" || insertFRReq.Target != frSpec.TargetServiceAttachment || insertFRReq.IPAddress != gotAddr.SelfLink || insertFRReq.Network != frSpec.Network {
		t.Fatalf("GetOrCreatePSCForwardingRule = (%+v, %v), req=%+v", gotFR, err, insertFRReq)
	}
	if err := svc.DeleteForwardingRule(ctx, "proj", "us-central1", resName, ""); err == nil || fr == nil {
		t.Fatalf("empty owner DeleteForwardingRule: err=%v fr=%+v", err, fr)
	}
	if err := svc.DeleteForwardingRule(ctx, "proj", "us-central1", resName, "wrong"); !errors.Is(err, ErrOwnerMismatch) || fr == nil {
		t.Fatalf("DeleteForwardingRule mismatch: err=%v fr=%+v", err, fr)
	}
	if err := svc.DeleteAddress(ctx, "proj", "us-central1", resName, "wrong"); !errors.Is(err, ErrOwnerMismatch) || addr == nil {
		t.Fatalf("DeleteAddress mismatch: err=%v addr=%+v", err, addr)
	}
	for i := 0; i < 2; i++ {
		if err := svc.DeleteForwardingRule(ctx, "proj", "us-central1", resName, owner); err != nil || fr != nil {
			t.Fatalf("DeleteForwardingRule pass %d: err=%v fr=%+v", i, err, fr)
		}
		if err := svc.DeleteAddress(ctx, "proj", "us-central1", resName, owner); err != nil || addr != nil {
			t.Fatalf("DeleteAddress pass %d: err=%v addr=%+v", i, err, addr)
		}
	}
}

func TestComputeServiceManager_OperationErrorsAndPolling(t *testing.T) {
	ctx := context.Background()
	var transientPolls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/addresses/"):
			writeComputeNotFound(w)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/addresses"):
			var req computev1.Address
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-" + req.Name, Status: "RUNNING"})
		case strings.HasSuffix(r.URL.Path, "/operations/op-full"):
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-full", Status: "DONE", HttpErrorStatusCode: 412, HttpErrorMessage: "PRECONDITION_FAILED", Error: &computev1.OperationError{Errors: []*computev1.OperationErrorErrors{{Code: "IP_SPACE_EXHAUSTED", Message: "IP space exhausted"}}}})
		case strings.HasSuffix(r.URL.Path, "/operations/op-retry"):
			if transientPolls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 429, "message": "rate limit"}})
				return
			}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-retry", Status: "DONE"})
		case strings.HasSuffix(r.URL.Path, "/operations/op-timeout"):
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-timeout", Status: "RUNNING"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	svc, err := newComputeService("test", ts.Client(), ts.URL+"/", withPollOpts(PollOpts{Interval: 5 * time.Millisecond, Timeout: 40 * time.Millisecond}))
	if err != nil {
		t.Fatalf("newComputeService failed: %v", err)
	}
	sub := "projects/proj/regions/us-central1/subnetworks/s1"
	if _, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "full", Subnetwork: sub, Owner: "desc"}); !IsSubnetExhaustedErr(err) {
		t.Fatalf("expected IsSubnetExhaustedErr, got %v", err)
	}
	_, _ = svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "retry", Subnetwork: sub, Owner: "desc"})
	if transientPolls.Load() < 2 {
		t.Fatalf("expected transient poll retry, got %d polls", transientPolls.Load())
	}
	if _, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "timeout", Subnetwork: sub, Owner: "desc"}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "op-timeout") {
		t.Fatalf("expected wrapped DeadlineExceeded with op name, got %v", err)
	}
	if opErr := operationError(&computev1.Operation{Name: "op-http", Status: "DONE", HttpErrorStatusCode: 503, HttpErrorMessage: "UNAVAILABLE"}); opErr == nil || !strings.Contains(opErr.Error(), "UNAVAILABLE") {
		t.Fatalf("expected HTTP 503 error with empty Errors, got %v", opErr)
	}
}

func TestPSCEndpointResourceNameAndOwner(t *testing.T) {
	pvc := "pvc-12345678-1234-1234-1234-123456789012"
	n1 := PSCEndpointResourceName("proj-a", "us-central1", pvc)
	if !strings.HasPrefix(n1, pvc+"-") || len(n1) > maxRFC1035NameLen || n1 == PSCEndpointResourceName("proj-b", "us-central1", pvc) || n1 == PSCEndpointResourceName("proj-a", "us-east1", pvc) {
		t.Fatalf("bad resource name or collision: %q", n1)
	}
	rfc1035 := regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	for _, tc := range []struct{ proj, loc, inst string }{{"proj-a", "us-central1", ""}, {"proj-a", "us-central1", "123"}, {"proj-a", "us-central1", "---"}, {"example.com:proj", "us-central1-a", "UPPER_case"}, {"proj-a", "us-central1", "123_" + strings.Repeat("a-", 40)}} {
		if got := PSCEndpointResourceName(tc.proj, tc.loc, tc.inst); !rfc1035.MatchString(got) {
			t.Fatalf("invalid RFC 1035 name for %+v: %q (len=%d)", tc, got, len(got))
		}
	}
	if got, want := BuildPSCOwnershipDescription("drv", "p1", "us-central1", "i1"), "created-by=drv;project=p1;location=us-central1;instance=i1"; got != want {
		t.Fatalf("BuildPSCOwnershipDescription = %q, want %q", got, want)
	}
}

func TestValidation_TargetNetworkAndSubnetwork(t *testing.T) {
	owner := BuildPSCOwnershipDescription("drv", "p1", "us-east-west1", "pvc-1")
	sa, net := "projects/123456789012/regions/us-east-west1/serviceAttachments/sa-1", "projects/p1/global/networks/vpc"
	for i, tc := range []struct {
		target, gotNet string
		wantErr        bool
	}{
		{"https://compute.example.com/compute/v1/projects/example.com:tenant/regions/us-east-west1/serviceAttachments/sa-1", "https://compute.googleapis.com/compute/v1/projects/111/global/networks/vpc", false},
		{"projects/my-tenant/regions/us-east-west1/serviceAttachments/sa-1", net, false},
		{"projects/999999999999/regions/us-east-west1/serviceAttachments/sa-1", net, true},
		{"", net, true},
		{"projects/my-tenant/regions/us-east-west1/serviceAttachments/other", net, true},
		{"projects/my-tenant/regions/us-east1/serviceAttachments/sa-1", net, true},
		{"projects/my-tenant/zones/us-east-west1-a/serviceAttachments/sa-1", net, true},
		{"https://projects/my-tenant/regions/us-east-west1/serviceAttachments/sa-1", net, true},
		{sa, "projects/p1/global/networks/other", true},
		{sa, "", true},
		{sa, "projects/p2/global/networks/vpc", true},
	} {
		err := validateExistingForwardingRule(&ForwardingRule{Name: "fr", Target: tc.target, Network: tc.gotNet, Description: owner}, PSCForwardingRuleSpec{TargetServiceAttachment: sa, Network: net, Owner: owner})
		if (err != nil) != tc.wantErr || (tc.wantErr && (!errors.Is(err, ErrResourceConflict) || IsAlreadyExistsErr(err))) {
			t.Fatalf("case %d (%q, %q): err = %v, wantErr %v", i, tc.target, tc.gotNet, err, tc.wantErr)
		}
	}
	if !subnetworksMatch("https://compute.example.com/compute/v1/projects/123456/regions/us-central1/subnetworks/s1", "projects/example.com:p1/regions/us-central1/subnetworks/s1") {
		t.Fatal("expected domain:project subnetwork to match project number")
	}
	if err := validateExistingAddress(&Address{Name: "a", IP: "10.0.0.1", Subnetwork: "projects/p1/regions/us-central1/subnetworks/other", Description: owner}, AddressSpec{Subnetwork: "projects/p1/regions/us-central1/subnetworks/s1", Owner: owner}); !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("expected ErrResourceConflict on subnetwork mismatch, got %v", err)
	}
	if ServiceAttachmentTargetsMatch("projects/p-a/regions/r/serviceAttachments/sa", "projects/p-b/regions/r/serviceAttachments/sa") {
		t.Fatal("expected two different project IDs to be rejected")
	}
	if !NetworksMatch("https://compute.example.com/compute/v1/projects/123/global/networks/vpc", "projects/example.com:p1/global/networks/vpc") || NetworksMatch("", net) {
		t.Fatal("unexpected NetworksMatch result")
	}
}

func TestErrorPredicates(t *testing.T) {
	apiErr := func(code int, reason string) *googleapi.Error {
		e := &googleapi.Error{Code: code, Message: reason}
		if reason != "" {
			e.Errors = []googleapi.ErrorItem{{Reason: reason}}
		}
		return e
	}
	for _, tc := range []struct {
		code   int
		reason string
		want   bool
	}{{412, "IP_SPACE_EXHAUSTED", true}, {429, "rateLimitExceeded", false}, {403, "QUOTA_EXCEEDED", false}, {429, "RESOURCE_EXHAUSTED", false}, {429, "", false}} {
		if got := IsSubnetExhaustedErr(apiErr(tc.code, tc.reason)); got != tc.want {
			t.Errorf("IsSubnetExhaustedErr(%d %q) = %v, want %v", tc.code, tc.reason, got, tc.want)
		}
	}
	if !IsSubnetExhaustedErr(errors.New("no free IP left")) {
		t.Fatal("expected IsSubnetExhaustedErr true for message fallback")
	}
	if IsPermissionDeniedErr(apiErr(403, "quotaExceeded")) || !IsPermissionDeniedErr(apiErr(403, "forbidden")) || !IsPermissionDeniedErr(apiErr(403, "")) {
		t.Fatal("unexpected IsPermissionDeniedErr result")
	}
	if IsAlreadyExistsErr(apiErr(409, "resourceInUseByAnotherResource")) || !IsAlreadyExistsErr(apiErr(409, "alreadyExists")) {
		t.Fatal("unexpected IsAlreadyExistsErr result")
	}
}

func TestFakeService_AddressResolutionAndInUseDelete(t *testing.T) {
	ctx, f := context.Background(), NewFakeService()
	addr, err := f.GetOrCreateAddress(ctx, AddressSpec{Project: "p", Region: "r", Name: "a1", Subnetwork: "projects/p/regions/r/subnetworks/s", Owner: "own"})
	if err != nil {
		t.Fatalf("GetOrCreateAddress failed: %v", err)
	}
	fr, err := f.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: "fr1", Address: addr.SelfLink, TargetServiceAttachment: "projects/prod/regions/r/serviceAttachments/sa", Network: "projects/p/global/networks/n", Owner: "own"})
	if err != nil || fr.IPAddress != addr.IP {
		t.Fatalf("expected FR IPAddress %q, got (%+v, %v)", addr.IP, fr, err)
	}
	if err := f.DeleteAddress(ctx, "p", "r", "a1", "other"); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("expected ErrOwnerMismatch, got %v", err)
	}
	var gErr *googleapi.Error
	if err := f.DeleteAddress(ctx, "p", "r", "a1", "own"); !errors.As(err, &gErr) || gErr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 in-use error, got %v", err)
	}
	f.ForwardingRules["p/r2/fr-other"] = &ForwardingRule{Name: "fr-other", IPAddress: addr.IP, Description: "own"}
	f.ForwardingRules["p2/r/fr-other"] = &ForwardingRule{Name: "fr-other", IPAddress: addr.IP, Description: "own"}
	if err := f.DeleteForwardingRule(ctx, "p", "r", "fr1", "own"); err != nil {
		t.Fatalf("DeleteForwardingRule failed: %v", err)
	}
	if err := f.DeleteAddress(ctx, "p", "r", "a1", "own"); err != nil {
		t.Fatalf("DeleteAddress after FR delete failed (other region/project must not block): %v", err)
	}
}
