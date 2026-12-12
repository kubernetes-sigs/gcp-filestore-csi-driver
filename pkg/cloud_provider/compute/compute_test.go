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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	computev1 "google.golang.org/api/compute/v1"
)

func writeComputeNotFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": 404, "message": "not found", "errors": []map[string]string{{"reason": "notFound"}}},
	})
}

func TestComputeServiceManager_AddressAndForwardingRule(t *testing.T) {
	ctx := context.Background()
	var addr *computev1.Address
	var fr *computev1.ForwardingRule
	var insertAddrReq *computev1.Address
	var insertFRReq *computev1.ForwardingRule

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/addresses/pvc-1-psc"):
			if addr == nil {
				writeComputeNotFound(w)
				return
			}
			_ = json.NewEncoder(w).Encode(addr)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/addresses"):
			var req computev1.Address
			_ = json.NewDecoder(r.Body).Decode(&req)
			insertAddrReq = &req
			addr = &computev1.Address{
				Name: req.Name, Address: "10.0.1.5",
				SelfLink:   "https://compute.googleapis.com/compute/v1/projects/proj/regions/us-central1/addresses/" + req.Name,
				Subnetwork: req.Subnetwork, Description: req.Description,
			}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-create", Status: "DONE"})
		case r.Method == http.MethodDelete && strings.HasSuffix(path, "/addresses/pvc-1-psc"):
			addr = nil
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-addr-del", Status: "DONE"})
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/forwardingRules/pvc-1-psc"):
			if fr == nil {
				writeComputeNotFound(w)
				return
			}
			_ = json.NewEncoder(w).Encode(fr)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/forwardingRules"):
			var req computev1.ForwardingRule
			_ = json.NewDecoder(r.Body).Decode(&req)
			insertFRReq = &req
			fr = &computev1.ForwardingRule{
				Name: req.Name, IPAddress: "10.0.1.5", Target: req.Target, Subnetwork: req.Subnetwork,
				Network: req.Network, Description: req.Description, PscConnectionId: 987654321,
				PscConnectionStatus: ForwardingRuleStatusAccepted,
			}
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-fr-create", Status: "DONE"})
		case r.Method == http.MethodDelete && strings.HasSuffix(path, "/forwardingRules/pvc-1-psc"):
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
	desc := BuildPSCOwnershipDescription("filestore.csi.storage.gke.io", "pvc-1")
	subnet := "projects/proj/regions/us-central1/subnetworks/default"

	gotAddr, err := svc.GetOrCreateAddress(ctx, "proj", "us-central1", "pvc-1-psc", subnet, "", desc)
	if err != nil || gotAddr.IP != "10.0.1.5" {
		t.Fatalf("GetOrCreateAddress = (%+v, %v), want IP 10.0.1.5", gotAddr, err)
	}
	if insertAddrReq.AddressType != "INTERNAL" || insertAddrReq.Purpose != "GCE_ENDPOINT" || len(insertAddrReq.Labels) != 0 {
		t.Fatalf("unexpected insert address request: %+v", insertAddrReq)
	}
	if gotAddr2, err := svc.GetOrCreateAddress(ctx, "proj", "us-central1", "pvc-1-psc", subnet, "", desc); err != nil || gotAddr2.IP != gotAddr.IP {
		t.Fatalf("idempotent GetOrCreateAddress = (%+v, %v), want IP %q", gotAddr2, err, gotAddr.IP)
	}

	saURI := "projects/producer/regions/us-central1/serviceAttachments/sa-1"
	wantNetwork := "projects/proj/global/networks/default"
	gotFR, err := svc.GetOrCreatePSCForwardingRule(ctx, "proj", "us-central1", "pvc-1-psc", gotAddr.SelfLink, saURI, wantNetwork, desc)
	if err != nil || gotFR.PscConnectionID != "987654321" || gotFR.PscConnectionStatus != ForwardingRuleStatusAccepted {
		t.Fatalf("GetOrCreatePSCForwardingRule = (%+v, %v)", gotFR, err)
	}
	if insertFRReq.LoadBalancingScheme != "" || len(insertFRReq.Labels) != 0 || insertFRReq.Subnetwork != "" ||
		insertFRReq.Target != saURI || insertFRReq.IPAddress != gotAddr.SelfLink || insertFRReq.Network != wantNetwork {
		t.Fatalf("unexpected FR insert payload: %+v", insertFRReq)
	}

	// Ownership mismatch on delete must NOT delete resource; matching owner deletes and tolerates NotFound.
	if err := svc.DeleteForwardingRule(ctx, "proj", "us-central1", "pvc-1-psc", "wrong-owner"); err != nil || fr == nil {
		t.Fatalf("DeleteForwardingRule mismatch: err=%v fr=%+v", err, fr)
	}
	if err := svc.DeleteAddress(ctx, "proj", "us-central1", "pvc-1-psc", "wrong-owner"); err != nil || addr == nil {
		t.Fatalf("DeleteAddress mismatch: err=%v addr=%+v", err, addr)
	}
	for i := 0; i < 2; i++ {
		if err := svc.DeleteForwardingRule(ctx, "proj", "us-central1", "pvc-1-psc", desc); err != nil || fr != nil {
			t.Fatalf("DeleteForwardingRule pass %d: err=%v fr=%+v", i, err, fr)
		}
		if err := svc.DeleteAddress(ctx, "proj", "us-central1", "pvc-1-psc", desc); err != nil || addr != nil {
			t.Fatalf("DeleteAddress pass %d: err=%v addr=%+v", i, err, addr)
		}
	}
}

func TestComputeServiceManager_OperationErrors(t *testing.T) {
	ctx := context.Background()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/addresses/full-psc"):
			writeComputeNotFound(w)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/addresses"):
			_ = json.NewEncoder(w).Encode(&computev1.Operation{Name: "op-full", Status: "RUNNING"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/operations/op-full"):
			_ = json.NewEncoder(w).Encode(&computev1.Operation{
				Name: "op-full", Status: "DONE", HttpErrorStatusCode: 412, HttpErrorMessage: "PRECONDITION_FAILED",
				Error: &computev1.OperationError{Errors: []*computev1.OperationErrorErrors{{Code: "IP_SPACE_EXHAUSTED", Message: "IP space exhausted"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	svc, err := NewComputeService("test", ts.Client(), ts.URL+"/")
	if err != nil {
		t.Fatalf("NewComputeService failed: %v", err)
	}
	_, err = svc.GetOrCreateAddress(ctx, "proj", "us-central1", "full-psc", "projects/proj/regions/us-central1/subnetworks/s1", "", "desc")
	if !IsSubnetExhaustedErr(err) {
		t.Fatalf("expected IsSubnetExhaustedErr(true), got err: %v", err)
	}
}

func TestValidateExistingForwardingRule_TargetNormalization(t *testing.T) {
	desc := BuildPSCOwnershipDescription("filestore.csi.storage.gke.io", "pvc-1")
	expected := "projects/123456789012/regions/us-east-west1/serviceAttachments/sa-1"
	cases := []struct {
		name           string
		existingTarget string
		expectedTarget string
		wantErr        bool
	}{
		{"https domain-scoped project ID matches number", "https://compute.example.com/compute/v1/projects/example.com:tenant-proj/regions/us-east-west1/serviceAttachments/sa-1", expected, false},
		{"relative project ID matches number", "projects/my-tenant-proj/regions/us-east-west1/serviceAttachments/sa-1", expected, false},
		{"trailing slash and query normalized", "HTTPS://COMPUTE.GOOGLEAPIS.COM/compute/v1/projects/my-tenant-proj/regions/us-east-west1/serviceAttachments/sa-1/?alt=json", expected, false},
		{"different SA name rejected", "https://compute.example.com/compute/v1/projects/example.com:tenant-proj/regions/us-east-west1/serviceAttachments/sa-other", expected, true},
		{"case difference rejected", "https://www.googleapis.com/compute/v1/projects/my-tenant-proj/regions/us-east-west1/serviceAttachments/SA-1", expected, true},
		{"different region rejected", "https://www.googleapis.com/compute/v1/projects/my-tenant-proj/regions/us-east1/serviceAttachments/sa-1", expected, true},
		{"malformed zones path rejected", "projects/my-tenant-proj/zones/us-east-west1-a/serviceAttachments/sa-1", expected, true},
		{"projects as URL host rejected", "https://projects/my-tenant-proj/regions/us-east-west1/serviceAttachments/sa-1", expected, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := &ForwardingRule{Name: "pvc-1-psc", Target: tc.existingTarget, Description: desc}
			err := validateExistingForwardingRule(fr, tc.expectedTarget, desc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr && !IsAlreadyExistsErr(err) {
				t.Errorf("expected AlreadyExists error, got %v", err)
			}
		})
	}
}
