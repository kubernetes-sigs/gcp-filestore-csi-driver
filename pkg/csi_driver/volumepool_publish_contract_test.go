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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
)

// apiReply is an HTTP response of the Volume Pool API.
type apiReply struct {
	code        int
	contentType string
	body        string
}

// apiErrorReply returns the JSON error response (https://google.aip.dev/193)
// that the Volume Pool API sends for an error with the given HTTP code,
// canonical status and message. Unlike file.FakeVolumePoolError, it carries
// error details, as the API's errors can.
func apiErrorReply(code int, canonicalStatus, message string) *apiReply {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"status":  canonicalStatus,
			"details": []any{map[string]any{
				"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": canonicalStatus,
				"domain": "file.googleapis.com",
			}},
		},
	})
	return &apiReply{code: code, contentType: "application/json; charset=UTF-8", body: string(body)}
}

// htmlReply returns an HTML error page, as a proxy in front of the API sends.
func htmlReply(code int) *apiReply {
	return &apiReply{code: code, contentType: "text/html; charset=UTF-8", body: fmt.Sprintf("<html><body><h1>%d %s</h1></body></html>", code, http.StatusText(code))}
}

// volumePoolAPIServer answers the Volume Pool API's GET and PATCH calls for one
// HOT volume, so that the file service's real HTTP client, and the googleapi
// errors that it builds from the API's responses, can be tested together with
// the driver.
type volumePoolAPIServer struct {
	*httptest.Server
	name string

	mu          sync.Mutex
	ipAcls      []file.VolumePoolNfsExportOptions
	gets        int
	patches     int
	patchBodies []string
	unexpected  []string
	// getReply and patchReply, if set, answer the call instead of the volume;
	// a PATCH that they answer doesn't change the IP ACLs.
	getReply, patchReply *apiReply
	// rewriteIpAcls, if set, rewrites the IP ACLs that a PATCH sets before
	// they are stored and returned, as an API that lists entries, IP ranges or
	// security flavors in another order would.
	rewriteIpAcls func([]file.VolumePoolNfsExportOptions) []file.VolumePoolNfsExportOptions
	// blockMethod, if set, holds the requests with that method until the
	// client gives up, or the test ends, reporting each blocked method on blocked.
	blockMethod string
	blocked     chan string
	released    chan struct{}
}

func newVolumePoolAPIServer(t *testing.T, name string, ipAcls []file.VolumePoolNfsExportOptions) *volumePoolAPIServer {
	t.Helper()
	s := &volumePoolAPIServer{name: name, ipAcls: ipAcls, blocked: make(chan string, 4), released: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	// Cleanups run last-in first-out: release the held requests, so that
	// Close doesn't wait for them.
	t.Cleanup(s.Close)
	t.Cleanup(func() { close(s.released) })
	return s
}

func (s *volumePoolAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	block := s.blockMethod == r.Method
	s.mu.Unlock()
	if block {
		// The server notices that the client went away only once it has
		// read the request body.
		io.Copy(io.Discard, r.Body)
		select {
		case s.blocked <- r.Method:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-s.released:
		}
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path != "/v1beta1/"+s.name {
		s.unexpected = append(s.unexpected, r.Method+" "+r.URL.String())
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var reply *apiReply
	switch r.Method {
	case http.MethodGet:
		s.gets++
		reply = s.getReply
	case http.MethodPatch:
		s.patches++
		if mask := r.URL.Query().Get("updateMask"); mask != "ipAcls" {
			s.unexpected = append(s.unexpected, "PATCH with updateMask "+mask)
		}
		reply = s.patchReply
		if reply == nil {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				s.unexpected = append(s.unexpected, "PATCH body read: "+err.Error())
			}
			s.patchBodies = append(s.patchBodies, string(raw))
			var body struct {
				IpAcls []file.VolumePoolNfsExportOptions `json:"ipAcls"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				s.unexpected = append(s.unexpected, "PATCH body: "+err.Error())
			}
			s.ipAcls = body.IpAcls
			if s.rewriteIpAcls != nil {
				s.ipAcls = s.rewriteIpAcls(s.ipAcls)
			}
		}
	default:
		s.unexpected = append(s.unexpected, r.Method+" "+r.URL.String())
	}
	if reply != nil {
		w.Header().Set("Content-Type", reply.contentType)
		w.WriteHeader(reply.code)
		io.WriteString(w, reply.body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"name":       s.name,
		"state":      file.VolumePoolVolumeStateHot,
		"mountPoint": map[string]string{"ipAddress": "10.1.1.9", "mountName": "vol_src"},
		"quotaMib":   "1024",
		"ipAcls":     s.ipAcls,
	})
}

// set changes the server's settings under its lock, since the server's
// goroutines read them.
func (s *volumePoolAPIServer) set(f func(s *volumePoolAPIServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// counts returns how many GETs and PATCHes the server answered.
func (s *volumePoolAPIServer) counts() (gets, patches int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets, s.patches
}

// volumeIpAcls returns the volume's IP ACLs on the server.
func (s *volumePoolAPIServer) volumeIpAcls() []file.VolumePoolNfsExportOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ipAcls
}

// recordedPatchBodies returns a copy of the raw JSON PATCH bodies received.
func (s *volumePoolAPIServer) recordedPatchBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.patchBodies)
}

func (s *volumePoolAPIServer) checkNoUnexpectedRequests(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.unexpected) != 0 {
		t.Errorf("the API got unexpected requests: %v", s.unexpected)
	}
}

// newRealClientPublishController returns a controller whose file service is
// the real Filestore client, talking to srv, and that knows nodes node-a,
// node-b and node-c, with IP addresses ipA, ipB and ipC.
func newRealClientPublishController(t *testing.T, srv *volumePoolAPIServer) *controllerServer {
	t.Helper()
	cs, _ := newVolumePoolTestController(t)
	svc, err := file.NewGCFSService("test", srv.Client(), srv.URL+"/", "")
	if err != nil {
		t.Fatalf("NewGCFSService() error = %v", err)
	}
	cs.config.fileService = svc
	cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{"node-a": ipA, "node-b": ipB, "node-c": ipC}}
	return cs
}

// The busy phrasings of the Volume Pool API's FAILED_PRECONDITION answers for a
// volume that another operation holds.
var volumePoolBusyMessages = []string{
	"another operation is in progress",
	"Volume is in use by another operation",
	"Volume has an ongoing operation",
	"volume has a conflicting operation",
	"Volume has an active conflicting operation",
}

// TestControllerPublishUnpublish_RealClientPatchErrors checks the code that
// Publish and Unpublish return for each answer of the API to the IP ACL update,
// as the real client sees it, and that a failed update changes nothing.
func TestControllerPublishUnpublish_RealClientPatchErrors(t *testing.T) {
	type row struct {
		name          string
		reply         *apiReply
		wantPublish   codes.Code
		wantUnpublish codes.Code
		// wantHint is whether the message asks for the project to be
		// allowlisted for the Volume Freeze and Thaw APIs.
		wantHint bool
		// wantUnpublishGets overrides the expected GET count on unpublish (1 if 0).
		wantUnpublishGets int
	}
	rows := []row{
		{name: "404 NOT_FOUND", reply: apiErrorReply(404, "NOT_FOUND", "Resource '"+testPublishVolumeName+"' was not found"), wantPublish: codes.NotFound, wantUnpublish: codes.OK},
		{name: "400 FAILED_PRECONDITION, IP ACL updates not enabled", reply: apiErrorReply(400, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"), wantPublish: codes.FailedPrecondition, wantUnpublish: codes.FailedPrecondition, wantHint: true},
		{name: "400 FAILED_PRECONDITION, other wording", reply: apiErrorReply(400, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1"), wantPublish: codes.FailedPrecondition, wantUnpublish: codes.FailedPrecondition, wantUnpublishGets: 2},
		{name: "400 INVALID_ARGUMENT", reply: apiErrorReply(400, "INVALID_ARGUMENT", "IP range 10.128.0.11/32 was used multiple times, only one use is allowed"), wantPublish: codes.InvalidArgument, wantUnpublish: codes.InvalidArgument},
		{name: "400 INVALID_ARGUMENT with busy wording", reply: apiErrorReply(400, "INVALID_ARGUMENT", "another operation is in progress"), wantPublish: codes.InvalidArgument, wantUnpublish: codes.InvalidArgument},
		{name: "403 PERMISSION_DENIED", reply: apiErrorReply(403, "PERMISSION_DENIED", "Permission 'file.volumes.update' denied"), wantPublish: codes.PermissionDenied, wantUnpublish: codes.PermissionDenied},
		{name: "409 ABORTED", reply: apiErrorReply(409, "ABORTED", "Resource is in an invalid state for update: concurrency contention, please retry"), wantPublish: codes.Aborted, wantUnpublish: codes.Aborted},
		{name: "429 RESOURCE_EXHAUSTED", reply: apiErrorReply(429, "RESOURCE_EXHAUSTED", "Quota exceeded for update requests"), wantPublish: codes.ResourceExhausted, wantUnpublish: codes.ResourceExhausted},
		{name: "500 INTERNAL", reply: apiErrorReply(500, "INTERNAL", "Internal error"), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		// Upstream's error model maps 5xx other than 504 to Internal.
		{name: "502 HTML page", reply: htmlReply(502), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "503 UNAVAILABLE", reply: apiErrorReply(503, "UNAVAILABLE", "The service is currently unavailable"), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "504 DEADLINE_EXCEEDED", reply: apiErrorReply(504, "DEADLINE_EXCEEDED", "Deadline exceeded"), wantPublish: codes.DeadlineExceeded, wantUnpublish: codes.DeadlineExceeded},
		{name: "504 HTML page", reply: htmlReply(504), wantPublish: codes.DeadlineExceeded, wantUnpublish: codes.DeadlineExceeded},
		{name: "unexpected 204", reply: &apiReply{code: 204}, wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "200 with a body that isn't JSON", reply: &apiReply{code: 200, contentType: "text/plain", body: "ok"}, wantPublish: codes.Internal, wantUnpublish: codes.Internal},
	}
	for _, msg := range volumePoolBusyMessages {
		rows = append(rows, row{name: "400 FAILED_PRECONDITION, busy: " + msg, reply: apiErrorReply(400, "FAILED_PRECONDITION", msg), wantPublish: codes.Aborted, wantUnpublish: codes.Aborted})
	}

	ctx := context.Background()
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			for _, rpc := range []struct {
				name    string
				initial []file.VolumePoolNfsExportOptions
				call    func(cs *controllerServer) error
				want    codes.Code
			}{
				{
					name:    "publish",
					initial: newVolumeIpAcls(),
					call: func(cs *controllerServer) error {
						_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
						return err
					},
					want: tc.wantPublish,
				},
				{
					name:    "unpublish",
					initial: []file.VolumePoolNfsExportOptions{rw(ipA)},
					call: func(cs *controllerServer) error {
						_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
						return err
					},
					want: tc.wantUnpublish,
				},
			} {
				t.Run(rpc.name, func(t *testing.T) {
					srv := newVolumePoolAPIServer(t, testPublishVolumeName, rpc.initial)
					srv.set(func(s *volumePoolAPIServer) { s.patchReply = tc.reply })
					cs := newRealClientPublishController(t, srv)

					err := rpc.call(cs)
					if got := status.Code(err); got != rpc.want {
						t.Fatalf("got error %v (code %v), want code %v", err, got, rpc.want)
					}
					if err != nil {
						if hint := strings.Contains(status.Convert(err).Message(), "allowlisted"); hint != tc.wantHint {
							t.Errorf("error = %v; allowlisting hint present = %v, want %v", err, hint, tc.wantHint)
						}
					}
					wantGets := 1
					if rpc.name == "unpublish" && tc.wantUnpublishGets > 0 {
						wantGets = tc.wantUnpublishGets
					}
					if gets, patches := srv.counts(); gets != wantGets || patches != 1 {
						t.Errorf("the API got %d GETs and %d PATCHes, want %d and 1", gets, patches, wantGets)
					}
					if diff := cmp.Diff(rpc.initial, srv.volumeIpAcls()); diff != "" {
						t.Errorf("IP ACLs changed although the update failed (-before +after):\n%s", diff)
					}
					srv.checkNoUnexpectedRequests(t)
				})
			}
		})
	}
}

// TestControllerPublishUnpublish_RealClientGetErrors checks the code that
// Publish and Unpublish return for each answer of the API to the GET of the
// volume, as the real client sees it, and that they then don't update the IP
// ACLs.
func TestControllerPublishUnpublish_RealClientGetErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		reply         *apiReply
		wantPublish   codes.Code
		wantUnpublish codes.Code
	}{
		{name: "404 NOT_FOUND", reply: apiErrorReply(404, "NOT_FOUND", "Resource '"+testPublishVolumeName+"' was not found"), wantPublish: codes.NotFound, wantUnpublish: codes.OK},
		{name: "403 PERMISSION_DENIED", reply: apiErrorReply(403, "PERMISSION_DENIED", "Permission 'file.volumes.get' denied"), wantPublish: codes.PermissionDenied, wantUnpublish: codes.PermissionDenied},
		{name: "429 RESOURCE_EXHAUSTED", reply: apiErrorReply(429, "RESOURCE_EXHAUSTED", "Quota exceeded for read requests"), wantPublish: codes.ResourceExhausted, wantUnpublish: codes.ResourceExhausted},
		{name: "500 INTERNAL", reply: apiErrorReply(500, "INTERNAL", "Internal error"), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "502 HTML page", reply: htmlReply(502), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "503 UNAVAILABLE", reply: apiErrorReply(503, "UNAVAILABLE", "The service is currently unavailable"), wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "504 DEADLINE_EXCEEDED", reply: apiErrorReply(504, "DEADLINE_EXCEEDED", "Deadline exceeded"), wantPublish: codes.DeadlineExceeded, wantUnpublish: codes.DeadlineExceeded},
		{name: "504 HTML page", reply: htmlReply(504), wantPublish: codes.DeadlineExceeded, wantUnpublish: codes.DeadlineExceeded},
		{name: "unexpected 204", reply: &apiReply{code: 204}, wantPublish: codes.Internal, wantUnpublish: codes.Internal},
		{name: "200 with a body that isn't JSON", reply: &apiReply{code: 200, contentType: "text/plain", body: "ok"}, wantPublish: codes.Internal, wantUnpublish: codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := []file.VolumePoolNfsExportOptions{rw(ipA)}
			for _, rpc := range []struct {
				name string
				call func(cs *controllerServer) error
				want codes.Code
			}{
				{
					name: "publish",
					call: func(cs *controllerServer) error {
						_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER))
						return err
					},
					want: tc.wantPublish,
				},
				{
					name: "unpublish",
					call: func(cs *controllerServer) error {
						_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
						return err
					},
					want: tc.wantUnpublish,
				},
			} {
				t.Run(rpc.name, func(t *testing.T) {
					srv := newVolumePoolAPIServer(t, testPublishVolumeName, initial)
					srv.set(func(s *volumePoolAPIServer) { s.getReply = tc.reply })
					cs := newRealClientPublishController(t, srv)

					err := rpc.call(cs)
					if got := status.Code(err); got != rpc.want {
						t.Fatalf("got error %v (code %v), want code %v", err, got, rpc.want)
					}
					if gets, patches := srv.counts(); gets != 1 || patches != 0 {
						t.Errorf("the API got %d GETs and %d PATCHes, want 1 and 0", gets, patches)
					}
					srv.checkNoUnexpectedRequests(t)
				})
			}
		})
	}
}

// TestControllerPublishUnpublish_RealClientSuccess checks the requests that a
// publish and an unpublish make through the real client.
func TestControllerPublishUnpublish_RealClientSuccess(t *testing.T) {
	ctx := context.Background()
	srv := newVolumePoolAPIServer(t, testPublishVolumeName, newVolumeIpAcls())
	cs := newRealClientPublishController(t, srv)

	resp, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
	if err != nil {
		t.Fatalf("ControllerPublishVolume() error = %v", err)
	}
	// The publish context has the mount point of the API's response.
	if diff := cmp.Diff(map[string]string{attrIP: "10.1.1.9", attrVolume: "vol_src"}, resp.GetPublishContext()); diff != "" {
		t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, srv.volumeIpAcls()); diff != "" {
		t.Errorf("IP ACLs after the publish mismatch (-want +got):\n%s", diff)
	}
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)); err != nil {
		t.Fatalf("repeated ControllerPublishVolume() error = %v", err)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume() error = %v", err)
	}
	if acls := srv.volumeIpAcls(); acls == nil || len(acls) != 0 {
		t.Errorf("IP ACLs after the unpublish = %#v, want an empty list", acls)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
		t.Fatalf("repeated ControllerUnpublishVolume() error = %v", err)
	}
	// The repeated publish and unpublish make no PATCH.
	if gets, patches := srv.counts(); gets != 4 || patches != 2 {
		t.Errorf("the API got %d GETs and %d PATCHes, want 4 and 2", gets, patches)
	}
	bodies := srv.recordedPatchBodies()
	if len(bodies) != 2 {
		t.Fatalf("recorded %d PATCH bodies, want 2", len(bodies))
	}
	var pubBody, unpubBody map[string]json.RawMessage
	if err := json.Unmarshal([]byte(bodies[0]), &pubBody); err != nil {
		t.Fatalf("failed to decode publish PATCH body %q: %v", bodies[0], err)
	}
	if string(pubBody["ipAcls"]) == "" || string(pubBody["ipAcls"]) == "null" {
		t.Errorf("publish PATCH body ipAcls = %s, want non-empty JSON array (body=%s)", pubBody["ipAcls"], bodies[0])
	}
	if err := json.Unmarshal([]byte(bodies[1]), &unpubBody); err != nil {
		t.Fatalf("failed to decode unpublish PATCH body %q: %v", bodies[1], err)
	}
	// Clearing IP ACLs requires an explicit JSON empty array rather than
	// omitting ipAcls or encoding null.
	if got := string(unpubBody["ipAcls"]); got != "[]" {
		t.Errorf("unpublish PATCH body ipAcls = %q, want %q (body=%s)", got, "[]", bodies[1])
	}
	srv.checkNoUnexpectedRequests(t)
}

// TestControllerPublishVolume_RealClientReorderedIpAcls checks that a publish
// succeeds when the API returns the IP ACLs that it set with the entries, the
// IP ranges of an entry and its security flavors in another order, and with
// every flavor listed twice, and that publishing again makes no PATCH.
func TestControllerPublishVolume_RealClientReorderedIpAcls(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	// A custom entry for a live node, which a multi-node publish keeps.
	handSet := file.VolumePoolNfsExportOptions{
		IpRanges:        []string{ipC},
		AccessMode:      file.VolumePoolAccessModeReadOnly,
		SquashMode:      file.VolumePoolSquashModeRoot,
		SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys, "KRB5"},
	}
	reorder := func(acls []file.VolumePoolNfsExportOptions) []file.VolumePoolNfsExportOptions {
		result := slices.Clone(acls)
		slices.Reverse(result)
		for i := range result {
			ranges := slices.Clone(result[i].IpRanges)
			slices.Reverse(ranges)
			flavors := slices.Clone(result[i].SecurityFlavors)
			slices.Reverse(flavors)
			result[i].IpRanges = ranges
			result[i].SecurityFlavors = append(flavors, flavors...)
		}
		return result
	}
	srv := newVolumePoolAPIServer(t, testPublishVolumeName, []file.VolumePoolNfsExportOptions{handSet, rw(ipB)})
	srv.set(func(s *volumePoolAPIServer) { s.rewriteIpAcls = reorder })
	cs := newRealClientPublishController(t, srv)

	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw)); err != nil {
		t.Fatalf("ControllerPublishVolume() error = %v", err)
	}
	// The fake stores the PATCHed entries, their IP ranges and their flavors
	// reversed, and lists each flavor twice.
	want := []file.VolumePoolNfsExportOptions{
		{
			IpRanges:        []string{ipA, ipB},
			AccessMode:      file.VolumePoolAccessModeReadWrite,
			SquashMode:      file.VolumePoolSquashModeNoRoot,
			SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys, file.VolumePoolSecurityFlavorAuthSys},
		},
		{
			IpRanges:        []string{ipC},
			AccessMode:      file.VolumePoolAccessModeReadOnly,
			SquashMode:      file.VolumePoolSquashModeRoot,
			SecurityFlavors: []string{"KRB5", file.VolumePoolSecurityFlavorAuthSys, "KRB5", file.VolumePoolSecurityFlavorAuthSys},
		},
	}
	if diff := cmp.Diff(want, srv.volumeIpAcls()); diff != "" {
		t.Errorf("IP ACLs after the publish mismatch (-want +got):\n%s", diff)
	}
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", mnmw)); err != nil {
		t.Fatalf("repeated ControllerPublishVolume() error = %v", err)
	}
	if gets, patches := srv.counts(); gets != 2 || patches != 1 {
		t.Errorf("the API got %d GETs and %d PATCHes, want 2 and 1", gets, patches)
	}
	srv.checkNoUnexpectedRequests(t)
}

// TestControllerPublishUnpublish_RealClientTimeouts checks that a call that the
// API doesn't answer before the CO's deadline, or that the CO cancels, returns
// DeadlineExceeded or Canceled, and changes nothing.
func TestControllerPublishUnpublish_RealClientTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		method   string
		cancel   bool
		wantCode codes.Code
	}{
		{name: "GET past the deadline", method: http.MethodGet, wantCode: codes.DeadlineExceeded},
		{name: "PATCH past the deadline", method: http.MethodPatch, wantCode: codes.DeadlineExceeded},
		{name: "PATCH canceled", method: http.MethodPatch, cancel: true, wantCode: codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rpc := range []struct {
				name    string
				initial []file.VolumePoolNfsExportOptions
				call    func(ctx context.Context, cs *controllerServer) error
			}{
				{
					name:    "publish",
					initial: newVolumeIpAcls(),
					call: func(ctx context.Context, cs *controllerServer) error {
						_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
						return err
					},
				},
				{
					name:    "unpublish",
					initial: []file.VolumePoolNfsExportOptions{rw(ipA)},
					call: func(ctx context.Context, cs *controllerServer) error {
						_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
						return err
					},
				},
			} {
				t.Run(rpc.name, func(t *testing.T) {
					srv := newVolumePoolAPIServer(t, testPublishVolumeName, rpc.initial)
					srv.set(func(s *volumePoolAPIServer) { s.blockMethod = tc.method })
					cs := newRealClientPublishController(t, srv)

					var ctx context.Context
					var cancel context.CancelFunc
					blockedMethod := make(chan string, 1)
					if tc.cancel {
						ctx, cancel = context.WithCancel(context.Background())
						go func() {
							select {
							case got := <-srv.blocked:
								blockedMethod <- got
								cancel()
							case <-ctx.Done():
							}
						}()
					} else {
						ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
					}
					defer cancel()

					err := rpc.call(ctx, cs)
					if got := status.Code(err); got != tc.wantCode {
						t.Fatalf("got error %v (code %v), want code %v", err, got, tc.wantCode)
					}
					if tc.cancel {
						select {
						case got := <-blockedMethod:
							if got != tc.method {
								t.Errorf("blocked method = %s, want %s", got, tc.method)
							}
						case <-time.After(time.Second):
							t.Errorf("cancel path did not observe blocked %s request", tc.method)
						}
					} else {
						select {
						case got := <-srv.blocked:
							if got != tc.method {
								t.Errorf("blocked method = %s, want %s", got, tc.method)
							}
						case <-time.After(time.Second):
							t.Errorf("server never received blocked %s request before deadline", tc.method)
						}
					}
					if diff := cmp.Diff(rpc.initial, srv.volumeIpAcls()); diff != "" {
						t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
					}
					// The lock is released: the next call isn't Aborted.
					srv.set(func(s *volumePoolAPIServer) { s.blockMethod = "" })
					if err := rpc.call(context.Background(), cs); err != nil {
						t.Errorf("call after the timeout: error = %v, want nil", err)
					}
				})
			}
		})
	}
}

// testUnfreezeOpName is the operation of the unfreezes that
// volumePoolUnfreezeAPIServer answers.
const testUnfreezeOpName = "projects/test-project/locations/us-central1/operations/op-unfreeze"

// volumePoolUnfreezeAPIServer answers, for one COLD volume, the GETs of the
// volume and its POST :unfreeze request, so that an unfreeze runs through the
// driver and the file service's real HTTP client without polling delays.
// Multi-poll retry behavior is tested directly in pkg/cloud_provider/file.
type volumePoolUnfreezeAPIServer struct {
	*httptest.Server
	t    *testing.T
	name string
	// unfreezeReply, if set, answers POST :unfreeze; otherwise POST :unfreeze
	// returns a completed operation (done: true) and switches the volume HOT
	// with a new mount point and the requested IP ACLs.
	unfreezeReply *apiReply

	mu sync.Mutex
	// lockHeld, if set, reports whether the driver holds the volume's lock;
	// unlocked lists the requests that came while it didn't.
	lockHeld func() bool
	unlocked []string
	state    string
	ipAcls   []file.VolumePoolNfsExportOptions
	requests []string
}

func newVolumePoolUnfreezeAPIServer(t *testing.T, name string, unfreezeReply *apiReply) *volumePoolUnfreezeAPIServer {
	t.Helper()
	s := &volumePoolUnfreezeAPIServer{t: t, name: name, unfreezeReply: unfreezeReply, state: file.VolumePoolVolumeStateCold}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *volumePoolUnfreezeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1beta1/")
	s.requests = append(s.requests, r.Method+" "+path)
	if s.lockHeld != nil && !s.lockHeld() {
		s.unlocked = append(s.unlocked, r.Method+" "+path)
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && path == s.name:
		vol := map[string]any{"name": s.name, "state": s.state, "quotaMib": "1024", "ipAcls": s.ipAcls}
		if s.state == file.VolumePoolVolumeStateHot {
			vol["mountPoint"] = map[string]string{"ipAddress": "10.1.2.7", "mountName": "share_7"}
		}
		json.NewEncoder(w).Encode(vol)
	case r.Method == http.MethodPost && path == s.name+":unfreeze":
		var body struct {
			IpAcls    []file.VolumePoolNfsExportOptions `json:"ipAcls"`
			RequestID string                            `json:"requestId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Errorf("unfreeze body: %v", err)
		}
		if body.RequestID == "" {
			s.t.Errorf("unfreeze request missing requestId")
		}
		if s.unfreezeReply != nil {
			w.Header().Set("Content-Type", s.unfreezeReply.contentType)
			w.WriteHeader(s.unfreezeReply.code)
			io.WriteString(w, s.unfreezeReply.body)
			return
		}
		s.ipAcls = body.IpAcls
		s.state = file.VolumePoolVolumeStateHot
		fmt.Fprintf(w, `{"name": %q, "done": true}`, testUnfreezeOpName)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestControllerPublishVolume_RealClientUnfreeze checks a publish of a COLD
// volume through the file service's real HTTP client: GET -> POST :unfreeze
// (with ipAcls and requestId) -> final GET -> PublishContext, error mapping on
// HTTP and completed-operation errors, and volume lock discipline across every
// request. Operation polling retries are tested directly in pkg/cloud_provider/file.
func TestControllerPublishVolume_RealClientUnfreeze(t *testing.T) {
	unfreezeStart := []string{"GET " + testPublishVolumeName, "POST " + testPublishVolumeName + ":unfreeze"}
	for _, tc := range []struct {
		name          string
		unfreezeReply *apiReply
		wantCode      codes.Code
		wantMsg       string // a part of the error message, if set
		wantRequests  []string
	}{
		{
			name:         "completed unfreeze returns new mount point",
			wantCode:     codes.OK,
			wantRequests: append(slices.Clone(unfreezeStart), "GET "+testPublishVolumeName),
		},
		{
			name:          "API refuses busy volume with Aborted",
			unfreezeReply: apiErrorReply(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "src-vol" has an ongoing operation`),
			wantCode:      codes.Aborted,
			wantMsg:       "ongoing operation",
			wantRequests:  unfreezeStart,
		},
		{
			name:          "API refuses allowlist-disabled project with FailedPrecondition and hint",
			unfreezeReply: apiErrorReply(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"),
			wantCode:      codes.FailedPrecondition,
			wantMsg:       volumePoolFreezeThawAllowlistHint,
			wantRequests:  unfreezeStart,
		},
		{
			name: "failed operation keeps canonical code",
			unfreezeReply: &apiReply{
				code:        http.StatusOK,
				contentType: "application/json",
				body:        fmt.Sprintf(`{"name": %q, "done": true, "error": {"code": 9, "message": "the volume's backup is missing"}}`, testUnfreezeOpName),
			},
			wantCode:     codes.FailedPrecondition,
			wantMsg:      "backup is missing",
			wantRequests: append(slices.Clone(unfreezeStart), "GET "+testPublishVolumeName),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newVolumePoolUnfreezeAPIServer(t, testPublishVolumeName, tc.unfreezeReply)
			cs, _ := newVolumePoolTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = true
			srv.mu.Lock()
			srv.lockHeld = func() bool {
				if cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
					cs.config.volumeLocks.Release(testPublishVolumeName)
					return false
				}
				return true
			}
			srv.mu.Unlock()
			svc, err := file.NewGCFSService("test", srv.Client(), srv.URL+"/", "")
			if err != nil {
				t.Fatalf("NewGCFSService() error = %v", err)
			}
			cs.config.fileService = svc
			cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{"node-a": ipA}}

			resp, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			expectCode(t, err, tc.wantCode)
			if err != nil {
				if !strings.Contains(err.Error(), tc.wantMsg) || strings.Count(err.Error(), "rpc error:") != 1 {
					t.Errorf("error = %q, want one rpc error that contains %q", err, tc.wantMsg)
				}
			} else if diff := cmp.Diff(map[string]string{attrIP: "10.1.2.7", attrVolume: "share_7"}, resp.GetPublishContext()); diff != "" {
				t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
			}
			srv.mu.Lock()
			requests, unlocked := srv.requests, srv.unlocked
			srv.mu.Unlock()
			if diff := cmp.Diff(tc.wantRequests, requests); diff != "" {
				t.Errorf("API requests mismatch (-want +got):\n%s", diff)
			}
			if len(unlocked) != 0 {
				t.Errorf("the volume's lock wasn't held during the requests %v", unlocked)
			}
			if !cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
				t.Errorf("the volume's lock is still held")
			}
		})
	}
}

// volumePoolErrorClassification is how the file package's predicates, and the
// driver, classify an error of a Volume Pool API call.
type volumePoolErrorClassification struct {
	IsNotFoundErr              bool
	IsHTTPNotFoundErr          bool
	IsAbortedErr               bool
	IsAlreadyExistsErr         bool
	IsFailedPreconditionErr    bool
	IsHTTPTooManyRequestsErr   bool
	VolumePoolNotFound         bool
	VolumePoolVolumeBusy       bool
	VolumePoolFreezeThawOff    bool
	VolumePoolStatusErrorCode  codes.Code
	UpdateVolumePoolIpAclsCode codes.Code
}

func classifyVolumePoolError(t *testing.T, err error) volumePoolErrorClassification {
	t.Helper()
	cs, fs := newPublishTestController(t)
	fs.updateIpAcls = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		return nil, err
	}
	_, updateErr := cs.updateVolumePoolIpAcls(context.Background(), testPublishVolumeName, nil)
	return volumePoolErrorClassification{
		IsNotFoundErr:              file.IsNotFoundErr(err),
		IsHTTPNotFoundErr:          file.IsHTTPNotFoundErr(err),
		IsAbortedErr:               file.IsAbortedErr(err),
		IsAlreadyExistsErr:         file.IsAlreadyExistsErr(err),
		IsFailedPreconditionErr:    file.IsFailedPreconditionErr(err),
		IsHTTPTooManyRequestsErr:   file.IsHTTPTooManyRequestsErr(err),
		VolumePoolNotFound:         isVolumePoolNotFound(err),
		VolumePoolVolumeBusy:       isVolumePoolVolumeBusy(err),
		VolumePoolFreezeThawOff:    isVolumePoolFreezeThawDisabled(err),
		VolumePoolStatusErrorCode:  status.Code(volumePoolStatusError(err)),
		UpdateVolumePoolIpAclsCode: status.Code(updateErr),
	}
}

// realClientUpdateError returns the error that the real client returns for an
// IP ACL update that the API answers with reply.
func realClientUpdateError(t *testing.T, reply *apiReply) error {
	t.Helper()
	srv := newVolumePoolAPIServer(t, testPublishVolumeName, nil)
	srv.set(func(s *volumePoolAPIServer) { s.patchReply = reply })
	svc, err := file.NewGCFSService("test", srv.Client(), srv.URL+"/", "")
	if err != nil {
		t.Fatalf("NewGCFSService() error = %v", err)
	}
	_, err = svc.UpdateVolumePoolVolumeIpAcls(context.Background(), testPublishVolumeName, []file.VolumePoolNfsExportOptions{rw(ipA)})
	if err == nil {
		t.Fatalf("UpdateVolumePoolVolumeIpAcls() with HTTP %d succeeded, want an error", reply.code)
	}
	return err
}

// TestVolumePoolErrors_FakeMatchesRealClient checks that the errors that tests
// inject with file.FakeVolumePoolError, and that the fake file service returns,
// are classified like the errors that the real client returns for the same API
// answers: the tests that use them then take the branches that production
// takes.
func TestVolumePoolErrors_FakeMatchesRealClient(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name            string
		code            int
		canonicalStatus string
		message         string
	}{
		{"not found", 404, "NOT_FOUND", "Resource '" + testPublishVolumeName + "' was not found"},
		{"IP ACL updates not enabled", 400, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"},
		{"busy", 400, "FAILED_PRECONDITION", "another operation is in progress"},
		{"busy share", 400, "FAILED_PRECONDITION", "Volume has an active conflicting operation"},
		{"other FAILED_PRECONDITION", 400, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1"},
		{"INVALID_ARGUMENT", 400, "INVALID_ARGUMENT", "IP range 10.128.0.11/32 was used multiple times, only one use is allowed"},
		{"PERMISSION_DENIED", 403, "PERMISSION_DENIED", "Permission 'file.volumes.update' denied"},
		{"ABORTED", 409, "ABORTED", "Resource is in an invalid state for update: concurrency contention, please retry"},
		{"ALREADY_EXISTS", 409, "ALREADY_EXISTS", "Resource already exists"},
		{"RESOURCE_EXHAUSTED", 429, "RESOURCE_EXHAUSTED", "Quota exceeded for update requests"},
		{"DEADLINE_EXCEEDED", 504, "DEADLINE_EXCEEDED", "Deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			real := classifyVolumePoolError(t, realClientUpdateError(t, apiErrorReply(tc.code, tc.canonicalStatus, tc.message)))
			fake := classifyVolumePoolError(t, file.FakeVolumePoolError(tc.code, tc.canonicalStatus, tc.message))
			if diff := cmp.Diff(real, fake); diff != "" {
				t.Errorf("FakeVolumePoolError is classified unlike the real client's error (-real +fake):\n%s", diff)
			}
		})
	}

	// The fake file service's own refusals of an IP ACL update.
	fakeService, err := file.NewFakeService()
	if err != nil {
		t.Fatalf("NewFakeService() error = %v", err)
	}
	if _, err := fakeService.CreateVolumePoolVolume(ctx, testPublishPool, "src-vol", 0); err != nil {
		t.Fatalf("CreateVolumePoolVolume() error = %v", err)
	}
	coldName := testPublishPool + "/volumes/cold-vol"
	if err := file.FakeAddVolumePoolVolume(fakeService, &file.PoolVolume{Name: coldName, State: file.VolumePoolVolumeStateCold}); err != nil {
		t.Fatalf("FakeAddVolumePoolVolume() error = %v", err)
	}
	var tooMany []string
	for i := 1; i <= file.MaxVolumePoolIpAclRanges+1; i++ {
		tooMany = append(tooMany, fmt.Sprintf("10.0.0.%d", i))
	}
	for _, tc := range []struct {
		name   string
		volume string
		acls   []file.VolumePoolNfsExportOptions
		reply  *apiReply
	}{
		{name: "missing volume", volume: testPublishPool + "/volumes/missing", acls: []file.VolumePoolNfsExportOptions{rw(ipA)}, reply: apiErrorReply(404, "NOT_FOUND", "Resource '"+testPublishPool+"/volumes/missing' was not found")},
		{name: "COLD volume", volume: coldName, acls: []file.VolumePoolNfsExportOptions{rw(ipA)}, reply: apiErrorReply(400, "FAILED_PRECONDITION", "Volume must be HOT to update its IP ACLs")},
		{name: "too many IP ranges", volume: testPublishVolumeName, acls: []file.VolumePoolNfsExportOptions{rw(tooMany...)}, reply: apiErrorReply(400, "INVALID_ARGUMENT", "At most 64 IP ranges are allowed")},
	} {
		t.Run("fake service: "+tc.name, func(t *testing.T) {
			_, fakeErr := fakeService.UpdateVolumePoolVolumeIpAcls(ctx, tc.volume, tc.acls)
			if fakeErr == nil {
				t.Fatalf("fake UpdateVolumePoolVolumeIpAcls() succeeded, want an error")
			}
			real := classifyVolumePoolError(t, realClientUpdateError(t, tc.reply))
			fake := classifyVolumePoolError(t, fakeErr)
			if diff := cmp.Diff(real, fake); diff != "" {
				t.Errorf("the fake's error is classified unlike the real client's error (-real +fake):\n%s", diff)
			}
		})
	}
}

// TestControllerUnpublishVolume_RealClientWarm exercises ControllerUnpublishVolume
// with --feature-volume-pool-warm enabled through the real Filestore HTTP client,
// verifying the exact PATCH query parameter (updateMask=state,ipAcls vs
// updateMask=ipAcls), JSON request body (state=WARM and explicit empty ipAcls=[]),
// and HTTP error mapping (404 -> OK, busy 400 -> Aborted, allowlist 400 ->
// FailedPrecondition with hint).
func TestControllerUnpublishVolume_RealClientWarm(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		initialState   string
		initialAcls    []file.VolumePoolNfsExportOptions
		nodeID         string
		patchReply     *apiReply
		wantCode       codes.Code
		wantMsg        string
		wantMask       string
		wantPatchState string
		wantPatchAcls  string
		wantFinalState string
	}{
		{
			name:           "last node removed patches state=WARM and ipAcls=[]",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:         "node-a",
			wantMask:       "state,ipAcls",
			wantPatchState: file.VolumePoolVolumeStateWarm,
			wantPatchAcls:  "[]",
			wantFinalState: file.VolumePoolVolumeStateWarm,
		},
		{
			name:           "already-empty HOT volume patches state=WARM and ipAcls=[]",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    nil,
			nodeID:         "node-a",
			wantMask:       "state,ipAcls",
			wantPatchState: file.VolumePoolVolumeStateWarm,
			wantPatchAcls:  "[]",
			wantFinalState: file.VolumePoolVolumeStateWarm,
		},
		{
			name:           "multi-node unpublish leaving another node patches ipAcls only",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipB)},
			nodeID:         "node-a",
			wantMask:       "ipAcls",
			wantFinalState: file.VolumePoolVolumeStateHot,
		},
		{
			name:           "HTTP 404 on HOT to WARM PATCH returns OK",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:         "node-a",
			patchReply:     apiErrorReply(http.StatusNotFound, "NOT_FOUND", "volume not found"),
			wantCode:       codes.OK,
			wantMask:       "state,ipAcls",
			wantPatchState: file.VolumePoolVolumeStateWarm,
			wantPatchAcls:  "[]",
			wantFinalState: file.VolumePoolVolumeStateHot,
		},
		{
			name:           "busy HTTP 400 on HOT to WARM PATCH returns Aborted",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:         "node-a",
			patchReply:     apiErrorReply(http.StatusBadRequest, "FAILED_PRECONDITION", "another operation is in progress"),
			wantCode:       codes.Aborted,
			wantMask:       "state,ipAcls",
			wantPatchState: file.VolumePoolVolumeStateWarm,
			wantPatchAcls:  "[]",
			wantFinalState: file.VolumePoolVolumeStateHot,
		},
		{
			name:           "allowlist HTTP 400 on HOT to WARM PATCH returns FailedPrecondition with hint",
			initialState:   file.VolumePoolVolumeStateHot,
			initialAcls:    []file.VolumePoolNfsExportOptions{rw(ipA)},
			nodeID:         "node-a",
			patchReply:     apiErrorReply(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"),
			wantCode:       codes.FailedPrecondition,
			wantMsg:        volumePoolFreezeThawAllowlistHint,
			wantMask:       "state,ipAcls",
			wantPatchState: file.VolumePoolVolumeStateWarm,
			wantPatchAcls:  "[]",
			wantFinalState: file.VolumePoolVolumeStateHot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				state          = tc.initialState
				ipAcls         = tc.initialAcls
				gotMask        string
				gotRawBody     map[string]json.RawMessage
				patchCount     int
				unexpectedReqs []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path != "/v1beta1/"+testPublishVolumeName {
					unexpectedReqs = append(unexpectedReqs, r.Method+" "+r.URL.String())
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.Method {
				case http.MethodGet:
					vol := map[string]any{
						"name":     testPublishVolumeName,
						"state":    state,
						"quotaMib": "1024",
						"ipAcls":   ipAcls,
					}
					if state == file.VolumePoolVolumeStateHot {
						vol["mountPoint"] = map[string]string{"ipAddress": "10.1.1.9", "mountName": "vol_src"}
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(vol)
				case http.MethodPatch:
					patchCount++
					gotMask = r.URL.Query().Get("updateMask")
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						unexpectedReqs = append(unexpectedReqs, "read PATCH body: "+err.Error())
					}
					if err := json.Unmarshal(raw, &gotRawBody); err != nil {
						unexpectedReqs = append(unexpectedReqs, "decode PATCH raw body: "+err.Error())
					}
					if tc.patchReply != nil {
						w.Header().Set("Content-Type", tc.patchReply.contentType)
						w.WriteHeader(tc.patchReply.code)
						io.WriteString(w, tc.patchReply.body)
						return
					}
					var body struct {
						State  string                            `json:"state"`
						IpAcls []file.VolumePoolNfsExportOptions `json:"ipAcls"`
					}
					if err := json.Unmarshal(raw, &body); err != nil {
						unexpectedReqs = append(unexpectedReqs, "decode PATCH body: "+err.Error())
					}
					if body.State != "" {
						state = body.State
					}
					ipAcls = body.IpAcls
					vol := map[string]any{
						"name":     testPublishVolumeName,
						"state":    state,
						"quotaMib": "1024",
						"ipAcls":   ipAcls,
					}
					if state == file.VolumePoolVolumeStateHot {
						vol["mountPoint"] = map[string]string{"ipAddress": "10.1.1.9", "mountName": "vol_src"}
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(vol)
				default:
					unexpectedReqs = append(unexpectedReqs, r.Method+" "+r.URL.String())
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer srv.Close()

			cs, _ := newVolumePoolTestController(t)
			svc, err := file.NewGCFSService("test", srv.Client(), srv.URL+"/", "")
			if err != nil {
				t.Fatalf("NewGCFSService() error = %v", err)
			}
			cs.config.fileService = svc
			cs.config.features.FeatureVolumePools.WarmEnabled = true
			cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{"node-a": ipA, "node-b": ipB}}

			_, err = cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: tc.nodeID})
			expectCode(t, err, tc.wantCode)
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message = %q, want it to contain %q", status.Convert(err).Message(), tc.wantMsg)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(unexpectedReqs) != 0 {
				t.Errorf("unexpected API requests: %v", unexpectedReqs)
			}
			if patchCount != 1 {
				t.Fatalf("PATCH count = %d, want 1", patchCount)
			}
			if gotMask != tc.wantMask {
				t.Errorf("updateMask = %q, want %q", gotMask, tc.wantMask)
			}
			if tc.wantPatchState != "" {
				if got, want := string(gotRawBody["state"]), fmt.Sprintf("%q", tc.wantPatchState); got != want {
					t.Errorf("PATCH state = %s, want %s", got, want)
				}
			}
			if tc.wantPatchAcls != "" {
				if got := string(gotRawBody["ipAcls"]); got != tc.wantPatchAcls {
					t.Errorf("PATCH ipAcls = %s, want %s", got, tc.wantPatchAcls)
				}
			}
			if state != tc.wantFinalState {
				t.Errorf("final volume state = %q, want %q", state, tc.wantFinalState)
			}
		})
	}
}
