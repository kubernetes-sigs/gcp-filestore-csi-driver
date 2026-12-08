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
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/metrics"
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

	mu         sync.Mutex
	ipAcls     []file.VolumePoolNfsExportOptions
	gets       int
	patches    int
	unexpected []string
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
			var body struct {
				IpAcls []file.VolumePoolNfsExportOptions `json:"ipAcls"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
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

func (s *volumePoolAPIServer) checkNoUnexpectedRequests(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.unexpected) != 0 {
		t.Errorf("the API got unexpected requests: %v", s.unexpected)
	}
}

// newRealClientPublishController returns a controller whose file service is
// the real Filestore client, talking to srv, and that knows nodes node-a and
// node-b, with IP addresses ipA and ipB.
func newRealClientPublishController(t *testing.T, srv *volumePoolAPIServer) *controllerServer {
	t.Helper()
	cs, _ := newVolumePoolTestController(t)
	svc, err := file.NewGCFSService("test", srv.Client(), srv.URL+"/", "")
	if err != nil {
		t.Fatalf("NewGCFSService() error = %v", err)
	}
	cs.config.fileService = svc
	cs.config.volumePoolNodes = &volumePoolNodes{ips: fakeNodeIPs{"node-a": ipA, "node-b": ipB}}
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
	}
	rows := []row{
		{name: "404 NOT_FOUND", reply: apiErrorReply(404, "NOT_FOUND", "Resource '"+testPublishVolumeName+"' was not found"), wantPublish: codes.NotFound, wantUnpublish: codes.OK},
		{name: "400 FAILED_PRECONDITION, IP ACL updates not enabled", reply: apiErrorReply(400, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"), wantPublish: codes.FailedPrecondition, wantUnpublish: codes.FailedPrecondition, wantHint: true},
		{name: "400 FAILED_PRECONDITION, other wording", reply: apiErrorReply(400, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1"), wantPublish: codes.FailedPrecondition, wantUnpublish: codes.FailedPrecondition},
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
					if gets, patches := srv.counts(); gets != 1 || patches != 1 {
						t.Errorf("the API got %d GETs and %d PATCHes, want 1 and 1", gets, patches)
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
	srv.checkNoUnexpectedRequests(t)
}

// TestControllerPublishVolume_RealClientReorderedIpAcls checks that a publish
// succeeds when the API returns the IP ACLs that it set with the entries, the
// IP ranges of an entry and its security flavors in another order, and with
// every flavor listed twice, and that publishing again makes no PATCH.
func TestControllerPublishVolume_RealClientReorderedIpAcls(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	// An entry set by hand, which a multi-node publish keeps.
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

// TestControllerPublishVolume_RealClientEquivalentRule checks that publishing
// to a node that the IP ACLs already grant the rule that publishing writes, in
// another form, makes no PATCH and leaves the entry as it is.
func TestControllerPublishVolume_RealClientEquivalentRule(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		acl  file.VolumePoolNfsExportOptions
	}{
		{
			name: "unset modes and a /32 range",
			acl:  file.VolumePoolNfsExportOptions{IpRanges: []string{ipA + "/32"}, SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys}},
		},
		{
			name: "unspecified modes",
			acl: file.VolumePoolNfsExportOptions{
				IpRanges:        []string{ipA},
				AccessMode:      file.VolumePoolAccessModeUnspecified,
				SquashMode:      file.VolumePoolSquashModeUnspecified,
				SecurityFlavors: []string{file.VolumePoolSecurityFlavorAuthSys},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := []file.VolumePoolNfsExportOptions{tc.acl}
			srv := newVolumePoolAPIServer(t, testPublishVolumeName, initial)
			cs := newRealClientPublishController(t, srv)

			if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)); err != nil {
				t.Fatalf("ControllerPublishVolume() error = %v", err)
			}
			if gets, patches := srv.counts(); gets != 1 || patches != 0 {
				t.Errorf("the API got %d GETs and %d PATCHes, want 1 and 0", gets, patches)
			}
			if diff := cmp.Diff(initial, srv.volumeIpAcls()); diff != "" {
				t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
			}
			srv.checkNoUnexpectedRequests(t)
		})
	}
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
// volume, its unfreeze and the polls of the unfreeze operation, so that an
// unfreeze can run through the driver and the file service's real client.
type volumePoolUnfreezeAPIServer struct {
	*httptest.Server
	t    *testing.T
	name string
	// opReply, if set, answers the polls of the operation, or the first
	// opReplyPolls of them if that is set; otherwise, and after those, the
	// first poll reports the operation done, and the volume is HOT, with a
	// new mount point and the unfreeze's IP ACLs.
	opReply *apiReply

	mu           sync.Mutex
	opReplyPolls int
	// dropPolls is how many polls, from the first, get no answer: the server
	// closes the connection, as a network failure does.
	dropPolls int
	// lockHeld, if set, reports whether the driver holds the volume's lock;
	// unlocked lists the requests that came while it didn't.
	lockHeld func() bool
	unlocked []string
	polls    int
	state    string
	ipAcls   []file.VolumePoolNfsExportOptions
	requests []string
}

func newVolumePoolUnfreezeAPIServer(t *testing.T, name string, opReply *apiReply) *volumePoolUnfreezeAPIServer {
	t.Helper()
	s := &volumePoolUnfreezeAPIServer{t: t, name: name, opReply: opReply, state: file.VolumePoolVolumeStateCold}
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
			IpAcls []file.VolumePoolNfsExportOptions `json:"ipAcls"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Errorf("unfreeze body: %v", err)
		}
		s.ipAcls = body.IpAcls
		fmt.Fprintf(w, `{"name": %q, "done": false}`, testUnfreezeOpName)
	case r.Method == http.MethodGet && path == testUnfreezeOpName:
		s.polls++
		if s.polls <= s.dropPolls {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				s.t.Errorf("failed to take over the connection: %v", err)
				return
			}
			conn.Close()
			return
		}
		if s.opReply != nil && (s.opReplyPolls == 0 || s.polls <= s.opReplyPolls) {
			w.Header().Set("Content-Type", s.opReply.contentType)
			w.WriteHeader(s.opReply.code)
			io.WriteString(w, s.opReply.body)
			return
		}
		s.state = file.VolumePoolVolumeStateHot
		fmt.Fprintf(w, `{"name": %q, "done": true}`, testUnfreezeOpName)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// dialTimeoutError is the error of a dial that times out, as the net package
// makes it: a timeout that matches context.DeadlineExceeded.
type dialTimeoutError struct{}

func (dialTimeoutError) Error() string   { return "i/o timeout" }
func (dialTimeoutError) Timeout() bool   { return true }
func (dialTimeoutError) Temporary() bool { return true }
func (dialTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// TestControllerPublishVolume_RealClientUnfreeze checks a publish of a COLD
// volume through the file service's real client: the unfreeze, the wait for its
// operation and the GET that follow give the volume's new mount point, also
// after a poll of the operation that gets HTTP 503, that fails in transport, or
// that times out at dial, and a poll of the operation that gets HTTP 404 gives
// Aborted, not NotFound, since the volume exists and the unfreeze's outcome is
// unknown. The driver holds the volume's lock during every request of the
// publish, and releases it when the publish ends.
func TestControllerPublishVolume_RealClientUnfreeze(t *testing.T) {
	unfreezeRequests := []string{"GET " + testPublishVolumeName, "POST " + testPublishVolumeName + ":unfreeze", "GET " + testUnfreezeOpName}
	for _, tc := range []struct {
		name         string
		opReply      *apiReply
		opReplyPolls int
		dropPolls    int
		// failDial, if set, is the dial of the publish, counting from 1,
		// that times out. Every request dials once: the volume's GET, the
		// unfreeze, then the polls.
		failDial         int32
		wantDialFailures int32
		wantCode         codes.Code
		wantMsg          string // a part of the error message, if set
		wantLog          string // a part of klog's output, if set
		wantRequests     []string
	}{
		{name: "the operation ends", wantCode: codes.OK, wantRequests: append(unfreezeRequests, "GET "+testPublishVolumeName)},
		{
			// The API still unfreezes the volume: the wait, and the lock,
			// go on, so that no unpublish or freeze acts on the volume
			// meanwhile.
			name:         "a poll gets HTTP 503, and the next one finds the operation done",
			opReply:      apiErrorReply(http.StatusServiceUnavailable, "UNAVAILABLE", "The service is currently unavailable"),
			opReplyPolls: 1,
			wantCode:     codes.OK,
			wantRequests: append(unfreezeRequests, "GET "+testUnfreezeOpName, "GET "+testPublishVolumeName),
		},
		{
			name:         "a poll fails in transport, and the next one finds the operation done",
			dropPolls:    1,
			wantCode:     codes.OK,
			wantRequests: append(unfreezeRequests, "GET "+testUnfreezeOpName, "GET "+testPublishVolumeName),
		},
		{
			// The timed-out poll never reaches the API. The warning shows
			// the dial's error alone: the wait hasn't timed out.
			name:             "a poll times out at dial, and the next one finds the operation done",
			failDial:         3,
			wantDialFailures: 1,
			wantCode:         codes.OK,
			wantLog:          "failed, polling it again: Get \"",
			wantRequests:     append(unfreezeRequests, "GET "+testPublishVolumeName),
		},
		{
			name:         "a poll doesn't find the operation",
			opReply:      apiErrorReply(http.StatusNotFound, "NOT_FOUND", "Operation not found"),
			wantCode:     codes.Aborted,
			wantMsg:      "was not found while waiting",
			wantRequests: unfreezeRequests,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureKlog(t)
			srv := newVolumePoolUnfreezeAPIServer(t, testPublishVolumeName, tc.opReply)
			cs, _ := newVolumePoolTestController(t)
			srv.mu.Lock()
			srv.opReplyPolls, srv.dropPolls = tc.opReplyPolls, tc.dropPolls
			srv.lockHeld = func() bool {
				if cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
					cs.config.volumeLocks.Release(testPublishVolumeName)
					return false
				}
				return true
			}
			srv.mu.Unlock()
			// A new connection for every request: Go's HTTP client sends a GET
			// again by itself if a reused connection closes without an answer,
			// which would hide a dropped poll from the file service.
			var dials, dialFailures atomic.Int32
			dialer := &net.Dialer{}
			client := &http.Client{Transport: &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if dials.Add(1) == tc.failDial {
						dialFailures.Add(1)
						return nil, &net.OpError{Op: "dial", Net: network, Err: dialTimeoutError{}}
					}
					return dialer.DialContext(ctx, network, addr)
				},
			}}
			svc, err := file.NewGCFSService("test", client, srv.URL+"/", "", file.WithVolumePoolPollOpts(file.PollOpts{Interval: time.Millisecond, Timeout: time.Second}))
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
			if got := dialFailures.Load(); got != tc.wantDialFailures {
				t.Errorf("%d dials timed out, want %d", got, tc.wantDialFailures)
			}
			if got := logs(); !strings.Contains(got, tc.wantLog) {
				t.Errorf("klog output doesn't contain %q:\n%s", tc.wantLog, got)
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

// TestControllerCapabilities_Golden checks every controller capability that the
// CO sees: without the Volume Pools feature, exactly the ones that the driver
// advertised before publishing was added, and with it, those and the publish
// capabilities.
func TestControllerCapabilities_Golden(t *testing.T) {
	base := []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
	}
	for _, tc := range []struct {
		name    string
		feature *FeatureVolumePools
		want    []csi.ControllerServiceCapability_RPC_Type
	}{
		{name: "no Volume Pools options", feature: nil, want: base},
		{name: "Volume Pools off", feature: &FeatureVolumePools{KubeClient: fake.NewSimpleClientset()}, want: base},
		{name: "Volume Pools on", feature: &FeatureVolumePools{Enabled: true}, want: append(append([]csi.ControllerServiceCapability_RPC_Type(nil), base...),
			csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
			csi.ControllerServiceCapability_RPC_PUBLISH_READONLY)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := initTestControllerDriver(t, tc.feature)
			resp, err := driver.cs.ControllerGetCapabilities(context.Background(), &csi.ControllerGetCapabilitiesRequest{})
			if err != nil {
				t.Fatalf("ControllerGetCapabilities() error = %v", err)
			}
			var got []csi.ControllerServiceCapability_RPC_Type
			for _, c := range resp.GetCapabilities() {
				got = append(got, c.GetRpc().GetType())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("controller capabilities mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishUnpublish_OtherVolumesWithFeature checks that, with the
// Volume Pools feature, volumes other than volume pool volumes are published
// and unpublished without any call, and without a Kubernetes client.
func TestControllerPublishUnpublish_OtherVolumesWithFeature(t *testing.T) {
	ctx := context.Background()
	for _, volumeID := range []string{
		"modeInstance/us-central1-c/myinstance/myshare",
		"modeMultishare/test-prefix/test-project/us-central1/test-instance/test-share",
	} {
		t.Run(volumeID, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.volumePoolNodes = nil

			for _, mode := range []csi.VolumeCapability_AccessMode_Mode{
				csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			} {
				req := publishRequest("node-a", mode)
				req.VolumeId = volumeID
				req.Readonly = true
				resp, err := cs.ControllerPublishVolume(ctx, req)
				if err != nil {
					t.Fatalf("ControllerPublishVolume(%v) error = %v", mode, err)
				}
				if len(resp.GetPublishContext()) != 0 {
					t.Errorf("PublishContext = %v, want none", resp.GetPublishContext())
				}
			}
			for _, nodeID := range []string{"node-a", ""} {
				if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: nodeID}); err != nil {
					t.Fatalf("ControllerUnpublishVolume(node %q) error = %v", nodeID, err)
				}
			}
			if len(fs.calls) != 0 {
				t.Errorf("file service called %v, want no calls", fs.calls)
			}
		})
	}
}

// TestControllerPublishVolume_SubstrateRequests replays an actor volume's life
// with the requests that Substrate sends: CreateVolume, then publishes with a
// SINGLE_NODE_WRITER mount capability, Readonly false and the volume context
// that CreateVolume returned, and unpublishes, then DeleteVolume. Every call
// acts on the volume that CreateVolume created, under the same lock key.
func TestControllerPublishVolume_SubstrateRequests(t *testing.T) {
	ctx := context.Background()
	cs, fs := newPublishTestController(t)
	var mu sync.Mutex
	var updated, deleted []string
	fs.updateIpAcls = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		mu.Lock()
		updated = append(updated, name)
		mu.Unlock()
		return fs.volumePoolTestService.UpdateVolumePoolVolumeIpAcls(ctx, name, acls)
	}
	fs.deleteVolume = func(ctx context.Context, name string) error {
		mu.Lock()
		deleted = append(deleted, name)
		mu.Unlock()
		return fs.Service.DeleteVolumePoolVolume(ctx, name)
	}

	created, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest("actor-vol-1", testPublishPool))
	if err != nil {
		t.Fatalf("CreateVolume() error = %v", err)
	}
	volumeID := created.GetVolume().GetVolumeId()
	wantName := volumePoolVolumeName(testPublishPool, "actor-vol-1")
	substratePublish := func(nodeID string) *csi.ControllerPublishVolumeRequest {
		return &csi.ControllerPublishVolumeRequest{
			VolumeId: volumeID,
			NodeId:   nodeID,
			VolumeCapability: &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
				AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			},
			Readonly:      false,
			VolumeContext: created.GetVolume().GetVolumeContext(),
		}
	}
	volumeIpAcls := func() []file.VolumePoolNfsExportOptions {
		t.Helper()
		vol, err := fs.Service.GetVolumePoolVolume(ctx, wantName)
		if err != nil {
			t.Fatalf("GetVolumePoolVolume() error = %v", err)
		}
		return vol.IpAcls
	}

	for _, step := range []struct {
		name string
		call func() (*csi.ControllerPublishVolumeResponse, error)
		// publish is whether the step publishes the volume, which returns
		// its mount point as the publish context.
		publish     bool
		wantCode    codes.Code
		wantMsg     string
		wantAcls    []file.VolumePoolNfsExportOptions
		wantUpdates int // in total so far
	}{
		{name: "resume on node A", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-a"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "resume on node A again", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-a"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "resume on node B while published to node A", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-b"))
		}, wantCode: codes.FailedPrecondition, wantMsg: `published to node "node-a"`, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipA)}, wantUpdates: 1},
		{name: "suspend on node A", call: func() (*csi.ControllerPublishVolumeResponse, error) {
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-a"})
			return &csi.ControllerPublishVolumeResponse{}, err
		}, wantAcls: []file.VolumePoolNfsExportOptions{}, wantUpdates: 2},
		{name: "resume on node B", publish: true, call: func() (*csi.ControllerPublishVolumeResponse, error) {
			return cs.ControllerPublishVolume(ctx, substratePublish("node-b"))
		}, wantAcls: []file.VolumePoolNfsExportOptions{rw(ipB)}, wantUpdates: 3},
	} {
		resp, err := step.call()
		if code := status.Code(err); code != step.wantCode {
			t.Fatalf("%s: got error %v (code %v), want code %v", step.name, err, code, step.wantCode)
		}
		// A publish returns the mount point that CreateVolume returned, which
		// a HOT volume keeps; an unpublish returns no publish context.
		wantContext := map[string]string{}
		if step.publish {
			wantContext = map[string]string{attrIP: created.GetVolume().GetVolumeContext()[attrIP], attrVolume: created.GetVolume().GetVolumeContext()[attrVolume]}
		}
		if err == nil {
			if diff := cmp.Diff(wantContext, resp.GetPublishContext(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("%s: PublishContext mismatch (-want +got):\n%s", step.name, diff)
			}
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, step.wantMsg) {
			t.Errorf("%s: error message = %q, want it to contain %q", step.name, msg, step.wantMsg)
		}
		if diff := cmp.Diff(step.wantAcls, volumeIpAcls(), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%s: IP ACLs mismatch (-want +got):\n%s", step.name, diff)
		}
		if got := len(updated); got != step.wantUpdates {
			t.Errorf("%s: IP ACLs updated %d times in total, want %d", step.name, got, step.wantUpdates)
		}
	}

	// CreateVolume, DeleteVolume, ControllerPublishVolume and
	// ControllerUnpublishVolume all serialize on the same canonical volume
	// lock key, so none can race on the same volume.
	name, err := volumePoolVolumeNameFromID(volumeID)
	if err != nil || name != wantName {
		t.Fatalf("volumePoolVolumeNameFromID(%q) = %q, %v; want %q, nil", volumeID, name, err, wantName)
	}
	if !cs.config.volumeLocks.TryAcquire(name) {
		t.Fatalf("the volume's lock is held")
	}
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID}); status.Code(err) != codes.Aborted {
		t.Errorf("DeleteVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	if _, err := cs.ControllerPublishVolume(ctx, substratePublish("node-b")); status.Code(err) != codes.Aborted {
		t.Errorf("ControllerPublishVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-b"}); status.Code(err) != codes.Aborted {
		t.Errorf("ControllerUnpublishVolume() while the volume's lock is held: error = %v, want code %v", err, codes.Aborted)
	}
	cs.config.volumeLocks.Release(name)
	if _, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volumeID}); err != nil {
		t.Errorf("DeleteVolume() after releasing lock: error = %v, want nil", err)
	}

	if diff := cmp.Diff([]string{wantName, wantName, wantName}, updated); diff != "" {
		t.Errorf("names of the volumes whose IP ACLs were updated mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{wantName}, deleted); diff != "" {
		t.Errorf("names of the deleted volumes mismatch (-want +got):\n%s", diff)
	}
	// Substrate unpublishes a deleted actor's volume: that succeeds.
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volumeID, NodeId: "node-b"}); err != nil {
		t.Errorf("ControllerUnpublishVolume() of the deleted volume: error = %v, want nil", err)
	}
}

// TestVolumePoolVolumeNameFromID_MatchesDeleteVolume checks that Publish and
// Unpublish accept exactly the volume IDs that DeleteVolume accepts, and act on
// the volume that DeleteVolume deletes, so that a change to one parser can't
// leave the other behind.
func TestVolumePoolVolumeNameFromID_MatchesDeleteVolume(t *testing.T) {
	ctx := context.Background()
	longest := "v" + strings.Repeat("0", 62)
	for _, id := range []string{
		buildVolumePoolVolumeID(testPublishPool, "pvc-1", "10.1.1.1"),
		buildVolumePoolVolumeID(testPublishPool, "pvc-1", ""),
		buildVolumePoolVolumeID(testPublishPool, longest, "10.1.1.1"),
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1?ip=10.1.1.1&extra=1",
		"volumepool://test%2Dproject/us-central1/my-pool/volumes/pvc-1?ip=10.1.1.1",
		buildVolumePoolVolumeID(testPublishPool, longest+"0", "10.1.1.1"),
		"volumepool://test-project/us-central1/my-pool/volumes/..?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/.?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/1pvc?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/PVC-1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc_1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc%2F1?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1/?ip=10.1.1.1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1#x",
		"volumepool://user@test-project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project:8080/us-central1/my-pool/volumes/pvc-1",
		"volumepool://Test-Project/us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/US-CENTRAL1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/My_Pool/volumes/pvc-1",
		"volumepool://test-project//my-pool/volumes/pvc-1",
		"volumepool:///us-central1/my-pool/volumes/pvc-1",
		"volumepool://test-project/us-central1/my-pool/vols/pvc-1",
		"volumepool://test-project/us-central1/my-pool/volumes/pvc-1/extra",
		// Mixed-case "VolumePool://..." prefixes are tested separately in
		// TestControllerPublishUnpublish_MixedCaseVolumePoolID: Publish and
		// Unpublish reject them with InvalidArgument, while DeleteVolume keeps
		// its pre-existing handling of non-lowercase prefixes.
	} {
		t.Run(id, func(t *testing.T) {
			name, nameErr := volumePoolVolumeNameFromID(id)

			cs, fs := newVolumePoolTestController(t)
			var deleted string
			fs.deleteVolume = func(_ context.Context, name string) error {
				deleted = name
				return nil
			}
			_, deleteErr := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})

			if (nameErr == nil) != (deleteErr == nil) {
				t.Fatalf("volumePoolVolumeNameFromID() error = %v, but DeleteVolume() error = %v", nameErr, deleteErr)
			}
			if nameErr != nil {
				if status.Code(nameErr) != codes.InvalidArgument || status.Code(deleteErr) != codes.InvalidArgument {
					t.Errorf("errors = %v and %v, want code %v for both", nameErr, deleteErr, codes.InvalidArgument)
				}
				if len(fs.calls) != 0 {
					t.Errorf("DeleteVolume() of an invalid ID called the file service: %v", fs.calls)
				}
				return
			}
			if name != deleted {
				t.Errorf("volumePoolVolumeNameFromID() = %q, but DeleteVolume() deleted %q", name, deleted)
			}
		})
	}
}

// TestControllerPublishUnpublish_ReusedAddress pins what happens, with the
// controller's real node lookup, to the entry of a node that is deleted while a
// volume is published to it, when GKE gives the node's address to a new node:
// the entry stays until an operator unpublishes the volume from every node.
// This is a known limitation: an IP ACL entry doesn't record its node.
func TestControllerPublishUnpublish_ReusedAddress(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(
		testNode("node-a", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipA}),
		testNode("node-b", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipB}),
	)
	nodes := newVolumePoolNodes(client)
	cs, fs := newPublishTestController(t)
	cs.config.volumePoolNodes = nodes
	mm := metrics.NewMetricsManager()
	mm.RegisterVolumePoolUnpublishUnknownNodeCountMetric()
	cs.config.metricsManager = mm
	unknownNodes := func() float64 {
		return counterValue(t, mm, "filestorecsi_volume_pool_unpublish_unknown_node_count")
	}
	stopCh := make(chan struct{})
	defer nodes.informers.Shutdown()
	defer close(stopCh)
	nodes.Start(stopCh)
	nodes.informers.WaitForCacheSync(stopCh)
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	updates := func() int {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.calls["UpdateVolumePoolVolumeIpAcls"]
	}

	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw)); err != nil {
		t.Fatalf("ControllerPublishVolume(node-a) error = %v", err)
	}
	if err := client.CoreV1().Nodes().Delete(ctx, "node-a", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("failed to delete node-a: %v", err)
	}
	waitForDeletedNodeIP(t, nodes.ips, "node-a", ipA, true)
	if _, err := client.CoreV1().Nodes().Create(ctx, testNode("node-z", v1.NodeAddress{Type: v1.NodeInternalIP, Address: ipA}), metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create node-z: %v", err)
	}
	waitForDeletedNodeIP(t, nodes.ips, "node-a", "", false)
	start, startUpdates := unknownNodes(), updates()

	// Unpublishing from node-a can't tell node-a's entry from node-z's, so
	// it leaves the IP ACLs unchanged, and counts it.
	logs := captureKlog(t)
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume(node-a) error = %v, want nil", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs after unpublishing from the deleted node mismatch (-want +got):\n%s", diff)
	}
	if got := unknownNodes() - start; got != 1 {
		t.Errorf("unpublishes from an unknown node counted: %v, want 1", got)
	}
	if got := logs(); !strings.Contains(got, `the IP address of node "node-a" is unknown`) {
		t.Errorf("logs don't warn about node-a's unknown address:\n%s", got)
	}

	// A single-node publish to another node is refused, naming the node that
	// has the address now.
	_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), `published to node "node-z"`) {
		t.Errorf("ControllerPublishVolume(node-b) error = %v, want FailedPrecondition naming node-z", err)
	}
	if got := updates() - startUpdates; got != 0 {
		t.Errorf("IP ACLs updated %d times, want 0", got)
	}

	// Unpublishing from every node removes the entry.
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID}); err != nil {
		t.Fatalf("ControllerUnpublishVolume(every node) error = %v", err)
	}
	if _, err := cs.ControllerPublishVolume(ctx, publishRequest("node-b", snw)); err != nil {
		t.Fatalf("ControllerPublishVolume(node-b) after unpublishing from every node: error = %v", err)
	}
	if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipB)}, testVolumeIpAcls(t, fs)); diff != "" {
		t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
	}
}

// TestControllerPublishUnpublish_OneChangePerVolume checks that a publish or an
// unpublish of a volume that starts while another publish or unpublish of it
// is between its GET and its PATCH is refused with Aborted, without any API
// call, so that no change to the volume's IP ACLs is lost in the controller.
func TestControllerPublishUnpublish_OneChangePerVolume(t *testing.T) {
	ctx := context.Background()
	mnmw := csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER
	publish := func(cs *controllerServer, nodeID string) error {
		_, err := cs.ControllerPublishVolume(ctx, publishRequest(nodeID, mnmw))
		return err
	}
	unpublish := func(cs *controllerServer, nodeID string) error {
		_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: nodeID})
		return err
	}
	for _, tc := range []struct {
		name     string
		initial  []file.VolumePoolNfsExportOptions
		outer    func(cs *controllerServer) error
		wantAcls []file.VolumePoolNfsExportOptions
	}{
		{
			name:     "during a publish",
			initial:  []file.VolumePoolNfsExportOptions{rw(ipC)},
			outer:    func(cs *controllerServer) error { return publish(cs, "node-a") },
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC, ipA)},
		},
		{
			name:     "during an unpublish",
			initial:  []file.VolumePoolNfsExportOptions{rw(ipC), rw(ipA)},
			outer:    func(cs *controllerServer) error { return unpublish(cs, "node-a") },
			wantAcls: []file.VolumePoolNfsExportOptions{rw(ipC)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initial)
			// The nested calls run in this goroutine, during the outer
			// call's GET; if they weren't refused, they would reach the GET
			// again, so a plain flag (not a sync.Once, which would deadlock)
			// keeps them from nesting further.
			var nestedPublish, nestedUnpublish error
			nested := false
			fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
				if !nested {
					nested = true
					nestedPublish = publish(cs, "node-b")
					nestedUnpublish = unpublish(cs, "node-c")
				}
				return fs.Service.GetVolumePoolVolume(ctx, name)
			}

			if err := tc.outer(cs); err != nil {
				t.Fatalf("outer call error = %v", err)
			}
			if status.Code(nestedPublish) != codes.Aborted {
				t.Errorf("concurrent ControllerPublishVolume(node-b) error = %v, want code %v", nestedPublish, codes.Aborted)
			}
			if status.Code(nestedUnpublish) != codes.Aborted {
				t.Errorf("concurrent ControllerUnpublishVolume(node-c) error = %v, want code %v", nestedUnpublish, codes.Aborted)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != 1 {
				t.Errorf("volume read %d times, want 1", got)
			}
			if diff := cmp.Diff(tc.wantAcls, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestControllerPublishVolume_ConcurrentWithDeleteVolume uses deterministic
// in-flight barriers to check:
//  1. Publish holding the shared per-volume lock rejects concurrent same-volume
//     DeleteVolume with Aborted and zero backend delete calls.
//  2. DeleteVolume holding the shared per-volume lock rejects concurrent
//     same-volume Publish with Aborted and zero backend calls.
//  3. Concurrent Publish and DeleteVolume on distinct volumes meet in flight
//     and exercise fakeServiceManager concurrently under -race.
func TestControllerPublishVolume_ConcurrentWithDeleteVolume(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	t.Run("publish holds lock against concurrent delete", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		inGet, releaseGet := make(chan struct{}), make(chan struct{})
		fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
			close(inGet)
			<-releaseGet
			return fs.Service.GetVolumePoolVolume(ctx, name)
		}
		pubDone := make(chan error, 1)
		go func() {
			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			pubDone <- err
		}()
		<-inGet
		_, delErr := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testPublishVolumeID})
		close(releaseGet)
		if err := <-pubDone; err != nil {
			t.Fatalf("ControllerPublishVolume() error = %v", err)
		}
		if status.Code(delErr) != codes.Aborted {
			t.Fatalf("concurrent DeleteVolume() error = %v, want Aborted", delErr)
		}
		fs.mu.Lock()
		delCalls := fs.calls["DeleteVolumePoolVolume"]
		fs.mu.Unlock()
		if delCalls != 0 {
			t.Errorf("aborted DeleteVolume made %d backend calls, want 0", delCalls)
		}
	})

	t.Run("delete holds lock against concurrent publish", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		inDel, releaseDel := make(chan struct{}), make(chan struct{})
		fs.deleteVolume = func(ctx context.Context, name string) error {
			close(inDel)
			<-releaseDel
			return fs.Service.DeleteVolumePoolVolume(ctx, name)
		}
		delDone := make(chan error, 1)
		go func() {
			_, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testPublishVolumeID})
			delDone <- err
		}()
		<-inDel
		_, pubErr := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		close(releaseDel)
		if err := <-delDone; err != nil {
			t.Fatalf("DeleteVolume() error = %v", err)
		}
		if status.Code(pubErr) != codes.Aborted {
			t.Fatalf("concurrent ControllerPublishVolume() error = %v, want Aborted", pubErr)
		}
		fs.mu.Lock()
		pubCalls := fs.calls["GetVolumePoolVolume"] + fs.calls["UpdateVolumePoolVolumeIpAcls"]
		fs.mu.Unlock()
		if pubCalls != 0 {
			t.Errorf("aborted ControllerPublishVolume made %d backend calls, want 0", pubCalls)
		}
		if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
			t.Errorf("ControllerUnpublishVolume() of deleted volume error = %v, want nil", err)
		}
	})

	t.Run("distinct volumes run concurrently", func(t *testing.T) {
		cs, fs := newPublishTestController(t)
		if _, err := fs.Service.CreateVolumePoolVolume(ctx, testPublishPool, "other-vol", 0); err != nil {
			t.Fatalf("CreateVolumePoolVolume(other-vol) error = %v", err)
		}
		otherID := buildVolumePoolVolumeID(testPublishPool, "other-vol", "10.1.1.9")

		pubIn, delIn := make(chan struct{}), make(chan struct{})
		fs.getVolume = func(ctx context.Context, name string) (*file.PoolVolume, error) {
			close(pubIn)
			<-delIn
			return fs.Service.GetVolumePoolVolume(ctx, name)
		}
		fs.deleteVolume = func(ctx context.Context, name string) error {
			close(delIn)
			<-pubIn
			return fs.Service.DeleteVolumePoolVolume(ctx, name)
		}

		var wg sync.WaitGroup
		var pubErr, delOtherErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, pubErr = cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
		}()
		go func() {
			defer wg.Done()
			_, delOtherErr = cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: otherID})
		}()
		wg.Wait()
		if pubErr != nil {
			t.Fatalf("distinct-volume Publish error = %v", pubErr)
		}
		if delOtherErr != nil {
			t.Fatalf("distinct-volume DeleteVolume error = %v", delOtherErr)
		}
	})
}

// TestControllerPublishVolume_SingleNodeRefusesSharedVolume checks that a
// single-node publish refuses a volume whose IP ACLs list two or more nodes,
// counting the node that it publishes to, even if no node has the other
// addresses: such entries come from multi-node publishes, and a single-node
// publish doesn't replace them, as it replaces the one entry of a node that is
// gone.
func TestControllerPublishVolume_SingleNodeRefusesSharedVolume(t *testing.T) {
	ctx := context.Background()
	const ipE = "10.128.0.15"
	for _, tc := range []struct {
		name    string
		initial []file.VolumePoolNfsExportOptions
	}{
		{name: "two entries that no node has", initial: []file.VolumePoolNfsExportOptions{rw(ipD), rw(ipE)}},
		{name: "two addresses that no node has, in one entry", initial: []file.VolumePoolNfsExportOptions{rw(ipD, ipE+"/32")}},
		{name: "the node's entry and one that no node has", initial: []file.VolumePoolNfsExportOptions{rw(ipA), rw(ipD)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeIpAcls(t, fs, tc.initial)

			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "published to 2 nodes") {
				t.Fatalf("ControllerPublishVolume() error = %v, want FailedPrecondition saying that the volume is published to 2 nodes", err)
			}
			if got := fs.calls["UpdateVolumePoolVolumeIpAcls"]; got != 0 {
				t.Errorf("IP ACLs updated %d times, want 0", got)
			}
			if diff := cmp.Diff(tc.initial, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs changed (-before +after):\n%s", diff)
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
