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

func writeComputeError(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": reason, "errors": []map[string]string{{"reason": reason}}}})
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
				writeComputeError(w, http.StatusNotFound, "notFound")
				return
			}
			_ = json.NewEncoder(w).Encode(addr)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/addresses"):
			var req computev1.Address
			_ = json.NewDecoder(r.Body).Decode(&req)
			insertAddrReq = &req
			addr = &computev1.Address{Name: req.Name, Address: "10.0.1.5", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, SelfLink: "https://compute.googleapis.com/compute/v1/projects/proj/regions/us-central1/addresses/" + req.Name, Subnetwork: req.Subnetwork, Description: req.Description}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-create", Status: "DONE"})
		case r.Method == http.MethodDelete && strings.HasSuffix(p, "/addresses/"+resName):
			addr = nil
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-del", Status: "DONE"})
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/forwardingRules/"+resName):
			if fr == nil {
				writeComputeError(w, http.StatusNotFound, "notFound")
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
	frSpec := PSCForwardingRuleSpec{Project: "proj", Region: "us-central1", Name: resName, Address: gotAddr.SelfLink, ExpectedIP: gotAddr.IP, TargetServiceAttachment: "projects/producer/regions/us-central1/serviceAttachments/sa-1", Network: "projects/proj/global/networks/default", Owner: owner}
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
	sub := "projects/proj/regions/us-central1/subnetworks/s1"
	var transientPolls atomic.Int32
	var retryDone atomic.Bool
	var timeoutPolls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/addresses/retry") && retryDone.Load():
			_ = json.NewEncoder(w).Encode(&computev1.Address{Name: "retry", Address: "10.0.1.5", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, Subnetwork: sub, Description: "desc"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/addresses/"):
			writeComputeError(w, http.StatusNotFound, "notFound")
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
			retryDone.Store(true)
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-retry", Status: "DONE"})
		case strings.HasSuffix(r.URL.Path, "/operations/op-timeout"):
			timeoutPolls.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 429, "message": "rate limit"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	svc, err := newComputeService("test", ts.Client(), ts.URL+"/", withPollOpts(PollOpts{Interval: 5 * time.Millisecond, Timeout: 40 * time.Millisecond}))
	if err != nil {
		t.Fatalf("newComputeService failed: %v", err)
	}
	if _, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "full", Subnetwork: sub, Owner: "desc"}); !IsSubnetExhaustedErr(err) {
		t.Fatalf("expected IsSubnetExhaustedErr, got %v", err)
	}
	gotRetry, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "retry", Subnetwork: sub, Owner: "desc"})
	if err != nil || gotRetry == nil || gotRetry.IP != "10.0.1.5" {
		t.Fatalf("GetOrCreateAddress(retry) = (%+v, %v), want IP 10.0.1.5 and nil error", gotRetry, err)
	}
	if transientPolls.Load() < 2 {
		t.Fatalf("expected transient poll retry, got %d polls", transientPolls.Load())
	}
	if _, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "proj", Region: "us-central1", Name: "timeout", Subnetwork: sub, Owner: "desc"}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "op-timeout") || !strings.Contains(err.Error(), "rate limit") || timeoutPolls.Load() == 0 {
		t.Fatalf("GetOrCreateAddress(timeout) err = %v (polls=%d), want wrapped DeadlineExceeded containing op-timeout and last poll error", err, timeoutPolls.Load())
	}
	if opErr := operationError(&computev1.Operation{Name: "op-http", Status: "DONE", HttpErrorStatusCode: 503, HttpErrorMessage: "UNAVAILABLE"}); opErr == nil || !strings.Contains(opErr.Error(), "UNAVAILABLE") {
		t.Fatalf("expected HTTP 503 error with empty Errors, got %v", opErr)
	}
	mgr := svc.(*computeServiceManager)
	if err := mgr.waitForRegionOp(ctx, "proj", "us-central1", nil); err == nil {
		t.Fatalf("waitForRegionOp(nil) = nil, want error")
	}
	if err := mgr.waitForRegionOp(ctx, "proj", "us-central1", &computev1.Operation{Status: "RUNNING"}); err == nil {
		t.Fatalf("waitForRegionOp(empty name) = nil, want error")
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
		err := validateExistingForwardingRule(&ForwardingRule{Name: "fr", IPAddress: "10.0.1.5", Target: tc.target, Network: tc.gotNet, Description: owner}, PSCForwardingRuleSpec{Address: "https://compute.example.com/compute/v1/projects/p1/regions/us-east-west1/addresses/a", ExpectedIP: "10.0.1.5", TargetServiceAttachment: sa, Network: net, Owner: owner})
		if (err != nil) != tc.wantErr || (tc.wantErr && (!errors.Is(err, ErrResourceConflict) || IsAlreadyExistsErr(err))) {
			t.Fatalf("case %d (%q, %q): err = %v, wantErr %v", i, tc.target, tc.gotNet, err, tc.wantErr)
		}
	}
	for _, ip := range []string{"", "10.0.1.9"} {
		if err := validateExistingForwardingRule(&ForwardingRule{Name: "fr", IPAddress: ip, Target: sa, Network: net, Description: owner}, PSCForwardingRuleSpec{Address: "10.0.1.5", TargetServiceAttachment: sa, Network: net, Owner: owner}); !errors.Is(err, ErrResourceConflict) {
			t.Errorf("validateExistingForwardingRule(IPAddress=%q) = %v, want ErrResourceConflict", ip, err)
		}
	}
	if !subnetworksMatch("https://compute.example.com/compute/v1/projects/123456/regions/us-central1/subnetworks/s1", "projects/example.com:p1/regions/us-central1/subnetworks/s1") {
		t.Fatal("expected domain:project subnetwork to match project number")
	}
	for _, tc := range []struct {
		name string
		addr *Address
	}{
		{"subnetwork_mismatch", &Address{Name: "a", IP: "10.0.0.1", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, Subnetwork: "projects/p1/regions/us-central1/subnetworks/other", Description: owner}},
		{"empty_ip", &Address{Name: "a", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, Subnetwork: "projects/p1/regions/us-central1/subnetworks/s1", Description: owner}},
		{"wrong_address_type", &Address{Name: "a", IP: "10.0.0.1", AddressType: "EXTERNAL", Purpose: addressPurposeGCEEndpoint, Subnetwork: "projects/p1/regions/us-central1/subnetworks/s1", Description: owner}},
		{"wrong_purpose", &Address{Name: "a", IP: "10.0.0.1", AddressType: addressTypeInternal, Purpose: "SHARED_LOADBALANCER_VIP", Subnetwork: "projects/p1/regions/us-central1/subnetworks/s1", Description: owner}},
	} {
		if err := validateExistingAddress(tc.addr, AddressSpec{Subnetwork: "projects/p1/regions/us-central1/subnetworks/s1", Owner: owner}); !errors.Is(err, ErrResourceConflict) {
			t.Errorf("validateExistingAddress(%s) = %v, want ErrResourceConflict", tc.name, err)
		}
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
	notFoundOp := operationError(&computev1.Operation{Name: "op-nf", Status: "DONE", HttpErrorStatusCode: 404, Error: &computev1.OperationError{Errors: []*computev1.OperationErrorErrors{{Code: "RESOURCE_NOT_FOUND"}}}})
	existsOp := operationError(&computev1.Operation{Name: "op-ae", Status: "DONE", HttpErrorStatusCode: 409, Error: &computev1.OperationError{Errors: []*computev1.OperationErrorErrors{{Code: "RESOURCE_ALREADY_EXISTS"}}}})
	if !IsNotFoundErr(notFoundOp) || IsAlreadyExistsErr(notFoundOp) || !IsAlreadyExistsErr(existsOp) || IsNotFoundErr(existsOp) {
		t.Fatalf("unexpected LRO predicate results: notFoundOp=%v existsOp=%v", notFoundOp, existsOp)
	}
}

func TestFakeService_AddressResolutionAndInUseDelete(t *testing.T) {
	ctx, f := context.Background(), NewFakeService()
	addr, err := f.GetOrCreateAddress(ctx, AddressSpec{Project: "p", Region: "r", Name: "a1", Subnetwork: "projects/p/regions/r/subnetworks/s", Owner: "own"})
	if err != nil {
		t.Fatalf("GetOrCreateAddress failed: %v", err)
	}
	fr, err := f.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: "fr1", Address: addr.SelfLink, ExpectedIP: addr.IP, TargetServiceAttachment: "projects/prod/regions/r/serviceAttachments/sa", Network: "projects/p/global/networks/n", Owner: "own"})
	if err != nil || fr.IPAddress != addr.IP || fr.PscConnectionStatus != ForwardingRuleStatusPending {
		t.Fatalf("GetOrCreatePSCForwardingRule(fr1) = (%+v, %v), want IP %q and status %q", fr, err, addr.IP, ForwardingRuleStatusPending)
	}
	if addr.AddressType != addressTypeInternal || addr.Purpose != addressPurposeGCEEndpoint {
		t.Fatalf("GetOrCreateAddress(a1) = (%q, %q), want (%q, %q)", addr.AddressType, addr.Purpose, addressTypeInternal, addressPurposeGCEEndpoint)
	}
	for _, addrRef := range []string{"projects/p/regions/r/addresses/a1", "a1"} {
		frName := "fr-" + strings.ReplaceAll(addrRef, "/", "-")
		got, err := f.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: frName, Address: addrRef, ExpectedIP: addr.IP, TargetServiceAttachment: "projects/prod/regions/r/serviceAttachments/sa", Network: "projects/p/global/networks/n", Owner: "own"})
		if err != nil || got.IPAddress != addr.IP {
			t.Errorf("GetOrCreatePSCForwardingRule(address=%q) = (%+v, %v), want IP %q", addrRef, got, err, addr.IP)
		}
		if err := f.DeleteForwardingRule(ctx, "p", "r", frName, "own"); err != nil {
			t.Fatalf("DeleteForwardingRule(%s) failed: %v", frName, err)
		}
	}
	injectErr := errors.New("injected")
	f.GetForwardingRuleErr = injectErr
	if _, err := f.GetForwardingRule(ctx, "p", "r", "fr1"); !errors.Is(err, injectErr) {
		t.Errorf("GetForwardingRule() err = %v, want %v", err, injectErr)
	}
	f.GetForwardingRuleErr = nil
	f.DeleteForwardingRuleErr = injectErr
	if err := f.DeleteForwardingRule(ctx, "p", "r", "fr1", "own"); !errors.Is(err, injectErr) {
		t.Errorf("DeleteForwardingRule() err = %v, want %v", err, injectErr)
	}
	f.DeleteForwardingRuleErr = nil
	f.DeleteAddressErr = injectErr
	if err := f.DeleteAddress(ctx, "p", "r", "a1", "own"); !errors.Is(err, injectErr) {
		t.Errorf("DeleteAddress() err = %v, want %v", err, injectErr)
	}
	f.DeleteAddressErr = nil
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

func TestValidation_RequiredResourcePaths(t *testing.T) {
	ctx := t.Context()
	for _, svc := range []Service{&computeServiceManager{}, NewFakeService()} {
		for _, sub := range []string{"", "regions/r/subnetworks/s"} {
			if _, err := svc.GetOrCreateAddress(ctx, AddressSpec{Project: "p", Region: "r", Name: "a", Subnetwork: sub, Owner: "own"}); err == nil {
				t.Errorf("%T.GetOrCreateAddress(subnetwork=%q) = nil, want error", svc, sub)
			}
		}
		for _, netPath := range []string{"", "global/networks/n", "projects/p/regions/r/networks/n"} {
			if _, err := svc.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: "fr", Address: "10.0.0.1", TargetServiceAttachment: "projects/prod/regions/r/serviceAttachments/sa", Network: netPath, Owner: "own"}); err == nil {
				t.Errorf("%T.GetOrCreatePSCForwardingRule(network=%q) = nil, want error", svc, netPath)
			}
		}
		for _, target := range []string{"", "sa", "projects/prod/zones/r-a/serviceAttachments/sa"} {
			if _, err := svc.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: "fr", Address: "10.0.0.1", TargetServiceAttachment: target, Network: "projects/p/global/networks/n", Owner: "own"}); err == nil {
				t.Errorf("%T.GetOrCreatePSCForwardingRule(target=%q) = nil, want error", svc, target)
			}
		}
		for _, tc := range []struct{ addr, expectedIP string }{
			{"", ""},
			{"projects/p/regions/r/addresses/a", ""},
			{"10.0.0.1", "not-an-ip"},
			{"10.0.0.1", "10.0.0.2"},
		} {
			if _, err := svc.GetOrCreatePSCForwardingRule(ctx, PSCForwardingRuleSpec{Project: "p", Region: "r", Name: "fr", Address: tc.addr, ExpectedIP: tc.expectedIP, TargetServiceAttachment: "projects/prod/regions/r/serviceAttachments/sa", Network: "projects/p/global/networks/n", Owner: "own"}); err == nil {
				t.Errorf("%T.GetOrCreatePSCForwardingRule(address=%q, expectedIP=%q) = nil, want error", svc, tc.addr, tc.expectedIP)
			}
		}
	}
}

func TestComputeServiceManager_DeleteOwnedOperationNotFoundAndNilResponses(t *testing.T) {
	const resName, sub, owner = "addr-1", "projects/proj/regions/us-central1/subnetworks/s1", "own"
	for _, tc := range []struct {
		name            string
		deleteStatus    int
		opStatus        int
		recheckStatus   int
		wantErr         bool
		wantNotFoundErr bool
	}{
		{name: "delete_404_succeeds", deleteStatus: http.StatusNotFound},
		{name: "op_404_recheck_404_succeeds", deleteStatus: http.StatusOK, opStatus: http.StatusNotFound, recheckStatus: http.StatusNotFound},
		{name: "op_404_recheck_exists_retries", deleteStatus: http.StatusOK, opStatus: http.StatusNotFound, recheckStatus: http.StatusOK, wantErr: true},
		{name: "op_404_recheck_500_retries", deleteStatus: http.StatusOK, opStatus: http.StatusNotFound, recheckStatus: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/addresses/"):
					if gets.Add(1) == 1 || tc.recheckStatus == http.StatusOK {
						_ = json.NewEncoder(w).Encode(&computev1.Address{Name: resName, Address: "10.0.1.5", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, Subnetwork: sub, Description: owner})
						return
					}
					if tc.recheckStatus == http.StatusNotFound {
						writeComputeError(w, http.StatusNotFound, "notFound")
						return
					}
					writeComputeError(w, tc.recheckStatus, "internalError")
				case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/addresses/"):
					if tc.deleteStatus == http.StatusNotFound {
						writeComputeError(w, http.StatusNotFound, "notFound")
						return
					}
					_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-del", Status: "RUNNING"})
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
					writeComputeError(w, tc.opStatus, "notFound")
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			svc, err := newComputeService("test", ts.Client(), ts.URL+"/", withPollOpts(PollOpts{Interval: 5 * time.Millisecond, Timeout: 40 * time.Millisecond}))
			if err != nil {
				t.Fatalf("newComputeService() failed: %v", err)
			}
			err = svc.DeleteAddress(t.Context(), "proj", "us-central1", resName, owner)
			if (err != nil) != tc.wantErr {
				t.Fatalf("DeleteAddress() err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && IsNotFoundErr(err) != tc.wantNotFoundErr {
				t.Fatalf("IsNotFoundErr(%v) = %v, want %v", err, IsNotFoundErr(err), tc.wantNotFoundErr)
			}
		})
	}

	t.Run("nil_json_responses", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("null"))
		}))
		defer ts.Close()
		svc, err := NewComputeService("test", ts.Client(), ts.URL+"/")
		if err != nil {
			t.Fatalf("NewComputeService() failed: %v", err)
		}
		if _, err := svc.(*computeServiceManager).getAddress(t.Context(), "proj", "us-central1", resName); err == nil {
			t.Errorf("getAddress(null) = nil error, want error")
		}
		if _, err := svc.GetForwardingRule(t.Context(), "proj", "us-central1", "fr-1"); err == nil {
			t.Errorf("GetForwardingRule(null) = nil error, want error")
		}
	})
}

func TestComputeServiceManager_InsertConflictAdopt(t *testing.T) {
	const resName, sub = "addr-1", "projects/proj/regions/us-central1/subnetworks/s1"
	for _, tc := range []struct {
		name, existingOwner string
		secondGetNotFound   bool
		wantErr             error
		wantRetryable       bool
	}{
		{name: "matching_owner", existingOwner: "own"},
		{name: "foreign_owner", existingOwner: "other", wantErr: ErrResourceConflict},
		{name: "conflict_then_not_found", secondGetNotFound: true, wantRetryable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					if gets.Add(1) == 1 || tc.secondGetNotFound {
						writeComputeError(w, http.StatusNotFound, "notFound")
						return
					}
					_ = json.NewEncoder(w).Encode(&computev1.Address{Name: resName, Address: "10.0.1.5", AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint, Subnetwork: sub, Description: tc.existingOwner})
				case http.MethodPost:
					writeComputeError(w, http.StatusConflict, "alreadyExists")
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			svc, err := NewComputeService("test", ts.Client(), ts.URL+"/")
			if err != nil {
				t.Fatalf("NewComputeService() failed: %v", err)
			}
			got, err := svc.GetOrCreateAddress(t.Context(), AddressSpec{Project: "proj", Region: "us-central1", Name: resName, Subnetwork: sub, Owner: "own"})
			if tc.wantRetryable {
				if err == nil || IsAlreadyExistsErr(err) || IsNotFoundErr(err) || errors.Is(err, ErrResourceConflict) {
					t.Fatalf("GetOrCreateAddress() err = %v, want distinct retryable error", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("GetOrCreateAddress() err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && got.IP != "10.0.1.5" {
				t.Fatalf("GetOrCreateAddress() IP = %q, want 10.0.1.5", got.IP)
			}
		})
	}
}

func TestComputeServiceManager_PostInsertReadbackValidated(t *testing.T) {
	const resName, sub = "addr-1", "projects/proj/regions/us-central1/subnetworks/s1"
	var inserted atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			if !inserted.Load() {
				writeComputeError(w, http.StatusNotFound, "notFound")
				return
			}
			_ = json.NewEncoder(w).Encode(&computev1.Address{Name: resName, Address: "10.0.1.5", AddressType: "EXTERNAL", Purpose: addressPurposeGCEEndpoint, Subnetwork: sub, Description: "own"})
		case http.MethodPost:
			inserted.Store(true)
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-create", Status: "DONE"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	svc, err := NewComputeService("test", ts.Client(), ts.URL+"/")
	if err != nil {
		t.Fatalf("NewComputeService() failed: %v", err)
	}
	if _, err := svc.GetOrCreateAddress(t.Context(), AddressSpec{Project: "proj", Region: "us-central1", Name: resName, Subnetwork: sub, Owner: "own"}); !errors.Is(err, ErrResourceConflict) {
		t.Fatalf("GetOrCreateAddress() err = %v, want ErrResourceConflict from post-insert check", err)
	}
}
