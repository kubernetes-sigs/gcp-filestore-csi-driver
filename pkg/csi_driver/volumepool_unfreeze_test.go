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
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
)

// waitForUnfreezeWg waits until every background unfreeze goroutine started on
// cs has exited, and fails the test if one still runs after 3 seconds.
func waitForUnfreezeWg(t *testing.T, cs *controllerServer) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		cs.unfreezeWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("background unfreeze goroutine still running after 3s")
	}
}

// waitForVolumeUnlocked waits until no call holds the lock of the volume name,
// such as an unfreeze that outlived the call that started it, and fails the
// test if a call still holds it after 3 seconds.
func waitForVolumeUnlocked(t *testing.T, cs *controllerServer, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cs.config.volumeLocks.TryAcquire(name) {
		if time.Now().After(deadline) {
			t.Fatalf("the lock of volume %q is still held", name)
		}
		runtime.Gosched()
	}
	cs.config.volumeLocks.Release(name)
}

// expiringContext is a context whose deadline passes when the test calls
// expire, so that a test can end a call's deadline at a chosen point without
// waiting for a timer.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *expiringContext) expire() { close(c.done) }

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// callerContext returns the context of a caller that leaves: it ends with
// DeadlineExceeded when the test calls expire, once, and with Canceled when
// the test calls cancel, which also runs at cleanup.
func callerContext(t *testing.T) (ctx context.Context, expire, cancel func()) {
	t.Helper()
	expiring := newExpiringContext()
	ctx, cancelCtx := context.WithCancel(expiring)
	t.Cleanup(cancelCtx)
	return ctx, func() {
		expiring.expire()
		<-ctx.Done()
	}, cancelCtx
}

// unfreezeFunc is the signature of the file service's UnfreezeVolumePoolVolume.
type unfreezeFunc func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error)

// blockedUnfreeze makes the first unfreeze of a publishTestService wait for the
// test, so that the test can act while the unfreeze runs and holds the
// volume's lock.
type blockedUnfreeze struct {
	// entered is closed when the first unfreeze starts.
	entered chan struct{}
	// release lets the first unfreeze go on. It can be called more than
	// once, and runs at cleanup, so that the unfreeze's goroutine doesn't
	// outlive the test.
	release func()
	// calls counts the unfreezes.
	calls atomic.Int32
}

// blockUnfreezes makes the first unfreeze of fs call onEnter, if set, with its
// context, close entered, wait for release, and then return what first
// returns; later unfreezes return what later returns, at once. first and later
// default to the fake's unfreeze.
func blockUnfreezes(t *testing.T, fs *publishTestService, onEnter func(ctx context.Context), first, later unfreezeFunc) *blockedUnfreeze {
	t.Helper()
	b := &blockedUnfreeze{entered: make(chan struct{})}
	released := make(chan struct{})
	var once sync.Once
	b.release = func() { once.Do(func() { close(released) }) }
	t.Cleanup(b.release)
	if first == nil {
		first = fs.Service.UnfreezeVolumePoolVolume
	}
	if later == nil {
		later = fs.Service.UnfreezeVolumePoolVolume
	}
	fs.unfreeze = func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		if b.calls.Add(1) > 1 {
			return later(ctx, name, acls)
		}
		if onEnter != nil {
			onEnter(ctx)
		}
		close(b.entered)
		<-released
		return first(ctx, name, acls)
	}
	return b
}

// waitStarted waits until the first unfreeze starts, and fails the test if it
// doesn't start within 3 seconds.
func (b *blockedUnfreeze) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the unfreeze didn't start within 3s")
	}
}

// waitEntered waits until the first unfreeze starts, and fails the test if
// published, the result of the publish that should start it, comes first, or
// if the unfreeze doesn't start within 3 seconds.
func (b *blockedUnfreeze) waitEntered(t *testing.T, published <-chan error) {
	t.Helper()
	select {
	case <-b.entered:
	case err := <-published:
		t.Fatalf("ControllerPublishVolume() returned %v without unfreezing the volume", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("the unfreeze didn't start within 3s")
	}
}

// publishAsync starts ControllerPublishVolume of testPublishVolumeID to node-a
// with ctx, and returns the channel that gets its error.
func publishAsync(ctx context.Context, cs *controllerServer) <-chan error {
	published := make(chan error, 1)
	go func() {
		_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
		published <- err
	}()
	return published
}

// receive returns the next value from ch, and fails the test if none comes
// within 3 seconds; what names the value in the failure.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("%s didn't come within 3s", what)
	}
	var zero T
	return zero
}

// expectVolumeLockedOut checks that every CSI call that takes the lock of the
// volume testPublishVolumeName, including CreateVolume, gets Aborted without
// an API call, as while an unfreeze holds the lock.
func expectVolumeLockedOut(t *testing.T, cs *controllerServer, fs *publishTestService) {
	t.Helper()
	ctx := context.Background()
	apiCalls := func() int {
		n := 0
		for _, call := range []string{"CreateVolumePoolVolume", "GetVolumePoolVolume", "UpdateVolumePoolVolumeIpAcls", "UpdateVolumePoolVolumeState", "UnfreezeVolumePoolVolume", "DeleteVolumePoolVolume"} {
			n += fs.callCount(call)
		}
		return n
	}
	before := apiCalls()
	for _, call := range []struct {
		name string
		run  func() error
	}{
		{name: "CreateVolume", run: func() error {
			_, err := cs.CreateVolume(ctx, newVolumePoolCreateRequest("src-vol", testPublishPool))
			return err
		}},
		{name: "ControllerPublishVolume", run: func() error {
			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER))
			return err
		}},
		{name: "ControllerUnpublishVolume", run: func() error {
			_, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			return err
		}},
		{name: "DeleteVolume", run: func() error {
			_, err := cs.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: testPublishVolumeID})
			return err
		}},
	} {
		if err := call.run(); status.Code(err) != codes.Aborted {
			t.Errorf("%s while an unfreeze holds the volume's lock: error = %v, want code %v", call.name, err, codes.Aborted)
		}
	}
	if after := apiCalls(); after != before {
		t.Errorf("the refused calls made %d API calls, want none", after-before)
	}
}

// TestUnfreezeVolumePoolVolume_ReleasesLockOnce checks that an unfreeze
// releases the volume's lock, which its caller hands over, exactly once, and
// only when the unfreeze ends, on every path: whether the unfreeze succeeds,
// the API refuses it, or the driver refuses the API's response, and whether
// the caller waits for it, or the caller's context ends before or while the
// unfreeze runs. The unfreeze runs on a context detached from the caller's,
// with no outer controller deadline so the file service owns all timeouts, and
// its goroutine ends too.
func TestUnfreezeVolumePoolVolume_ReleasesLockOnce(t *testing.T) {
	acls := []file.VolumePoolNfsExportOptions{rw(ipA)}
	refused := func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
		return nil, file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "src-vol" has an ongoing operation`)
	}
	const (
		callerWaits         = ""
		callerCanceledPrior = "canceled-before"
		callerExpiredPrior  = "expired-before"
		callerGoneDuring    = "during"
		callerCancelDuring  = "cancel-during"
	)
	for _, tc := range []struct {
		name string
		// callerGone is when the caller's context ends: never, before the
		// unfreeze starts (which aborts immediately without calling the API),
		// or while it runs.
		callerGone string
		// respond, if set, answers the unfreeze instead of the fake.
		respond   unfreezeFunc
		wantCode  codes.Code
		wantState string // the volume's state after the unfreeze
		wantCalls int32
	}{
		{name: "the unfreeze succeeds", wantCode: codes.OK, wantState: file.VolumePoolVolumeStateHot, wantCalls: 1},
		{name: "the API refuses the unfreeze", respond: refused, wantCode: codes.Aborted, wantState: file.VolumePoolVolumeStateCold, wantCalls: 1},
		{
			name: "the response has no mount point",
			respond: func(_ context.Context, name string, _ []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateHot, IpAcls: acls}, nil
			},
			wantCode:  codes.Aborted,
			wantState: file.VolumePoolVolumeStateCold,
			wantCalls: 1,
		},
		{
			name: "the response is another volume",
			respond: func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return &file.PoolVolume{Name: testPublishPool + "/volumes/other-vol", IpAddress: "10.1.2.9", MountName: "share_9", State: file.VolumePoolVolumeStateHot, IpAcls: acls}, nil
			},
			wantCode:  codes.Internal,
			wantState: file.VolumePoolVolumeStateCold,
			wantCalls: 1,
		},
		{name: "the caller's context canceled before the unfreeze started", callerGone: callerCanceledPrior, wantCode: codes.Canceled, wantState: file.VolumePoolVolumeStateCold, wantCalls: 0},
		{name: "the caller's deadline passed before the unfreeze started", callerGone: callerExpiredPrior, wantCode: codes.DeadlineExceeded, wantState: file.VolumePoolVolumeStateCold, wantCalls: 0},
		{name: "the caller's deadline passes while the unfreeze runs", callerGone: callerGoneDuring, wantCode: codes.DeadlineExceeded, wantState: file.VolumePoolVolumeStateHot, wantCalls: 1},
		{name: "the caller cancels while the unfreeze runs", callerGone: callerCancelDuring, wantCode: codes.Canceled, wantState: file.VolumePoolVolumeStateHot, wantCalls: 1},
		{name: "the caller's deadline passes while an unfreeze runs that the API refuses", callerGone: callerGoneDuring, respond: refused, wantCode: codes.DeadlineExceeded, wantState: file.VolumePoolVolumeStateCold, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
			// Set before entered is closed, and read after it is.
			var unfreezeCtx context.Context
			var unfreezeCtxErr error
			b := blockUnfreezes(t, fs, func(ctx context.Context) { unfreezeCtx, unfreezeCtxErr = ctx, ctx.Err() }, tc.respond, nil)
			if tc.callerGone == callerWaits {
				// Nothing has to happen while the unfreeze runs.
				b.release()
			}
			var unlocks atomic.Int32
			unlock := func() { unlocks.Add(1) }

			ctx, expire, cancel := callerContext(t)
			switch tc.callerGone {
			case callerCanceledPrior:
				cancel()
			case callerExpiredPrior:
				expire()
			}
			type result struct {
				vol *file.PoolVolume
				err error
			}
			returned := make(chan result, 1)
			go func() {
				vol, err := cs.unfreezeVolumePoolVolume(ctx, testPublishVolumeName, "node-a", ipA, acls, unlock)
				returned <- result{vol, err}
			}()
			switch tc.callerGone {
			case callerGoneDuring:
				b.waitStarted(t)
				expire()
			case callerCancelDuring:
				b.waitStarted(t)
				cancel()
			}
			r := receive(t, returned, "the result of unfreezeVolumePoolVolume")
			expectCode(t, r.err, tc.wantCode)
			if (r.vol != nil) != (tc.wantCode == codes.OK) {
				t.Errorf("unfreezeVolumePoolVolume() returned volume %+v with code %v", r.vol, tc.wantCode)
			}
			switch tc.callerGone {
			case callerWaits, callerCanceledPrior, callerExpiredPrior:
				// The lock is released before the result reaches the caller.
				if got := unlocks.Load(); got != 1 {
					t.Errorf("the lock was released %d times when the result reached the caller, want 1", got)
				}
			default:
				// The unfreeze still runs, and holds the lock.
				b.waitStarted(t)
				if got := unlocks.Load(); got != 0 {
					t.Errorf("the lock was released %d times while the unfreeze runs, want 0", got)
				}
				b.release()
			}
			waitForUnfreezeWg(t, cs)
			if got := unlocks.Load(); got != 1 {
				t.Errorf("the lock was released %d times after the unfreeze ended, want 1", got)
			}
			if got := b.calls.Load(); got != tc.wantCalls {
				t.Errorf("UnfreezeVolumePoolVolume called %d times, want %d", got, tc.wantCalls)
			}

			if tc.wantCalls > 0 {
				b.waitStarted(t)
				if unfreezeCtxErr != nil {
					t.Errorf("the unfreeze started on a context that had ended: %v", unfreezeCtxErr)
				}
				if deadline, ok := unfreezeCtx.Deadline(); ok {
					t.Errorf("the unfreeze's context has an outer deadline %v; want none so the file service owns all timeouts", deadline)
				}
				if unfreezeCtx.Err() != nil {
					t.Errorf("the detached unfreeze context ended unexpectedly: %v", unfreezeCtx.Err())
				}
			}
			vol, err := fs.Service.GetVolumePoolVolume(context.Background(), testPublishVolumeName)
			if err != nil || vol.State != tc.wantState {
				t.Fatalf("volume after the unfreeze = %+v, %v; want it %s", vol, err, tc.wantState)
			}
			if tc.wantState == file.VolumePoolVolumeStateHot {
				if diff := cmp.Diff(acls, vol.IpAcls); diff != "" {
					t.Errorf("IP ACLs after the unfreeze mismatch (-want +got):\n%s", diff)
				}
				if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
					t.Errorf("published tracker missing (node-a, %s) after successful unfreeze", ipA)
				}
			} else if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("published tracker recorded (node-a, %s) even though unfreeze did not succeed", ipA)
			}
		})
	}
}

// TestControllerPublishVolume_UnfreezeOutlivesCaller checks that an unfreeze
// whose caller gives up goes on, holding the volume's lock until it ends: the
// caller gets DeadlineExceeded or Canceled, every other call for the volume
// gets Aborted without reaching the API meanwhile, and after the unfreeze, the
// volume is published to the node, so that a publish returns the new mount
// point and an unpublish removes the node and moves the volume to WARM when
// --feature-volume-pool-warm is enabled.
func TestControllerPublishVolume_UnfreezeOutlivesCaller(t *testing.T) {
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, tc := range []struct {
		name     string
		wantCode codes.Code
	}{
		{name: "the caller's deadline passes", wantCode: codes.DeadlineExceeded},
		{name: "the caller cancels", wantCode: codes.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = true
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
			var unfreezeCtxErr error
			b := blockUnfreezes(t, fs, nil,
				func(ctx context.Context, name string, acls []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					// The unfreeze runs on a context detached from the caller's.
					unfreezeCtxErr = ctx.Err()
					return fs.Service.UnfreezeVolumePoolVolume(ctx, name, acls)
				},
				func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					// Only a call that didn't wait for the volume's lock gets
					// here; fail it rather than block.
					return nil, status.Error(codes.Internal, "the volume was unfrozen twice at once")
				})

			ctx, expire, cancel := callerContext(t)
			published := publishAsync(ctx, cs)
			b.waitEntered(t, published)
			if tc.wantCode == codes.DeadlineExceeded {
				expire()
			} else {
				cancel()
			}
			expectCode(t, receive(t, published, "the result of ControllerPublishVolume"), tc.wantCode)

			// While the unfreeze runs, every call that takes the volume's
			// lock is refused without an API call.
			b.waitStarted(t)
			expectVolumeLockedOut(t, cs, fs)

			b.release()
			waitForVolumeUnlocked(t, cs, testPublishVolumeName)
			waitForUnfreezeWg(t, cs)
			if unfreezeCtxErr != nil {
				t.Errorf("the unfreeze's context ended with the caller's: %v", unfreezeCtxErr)
			}
			if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
				t.Errorf("published tracker missing (node-a, %s) after detached unfreeze succeeded", ipA)
			}
			if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs after the unfreeze mismatch (-want +got):\n%s", diff)
			}

			// The retry finds the volume HOT and published to the node.
			resp, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", snw))
			expectCode(t, err, codes.OK)
			if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
				t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
			}
			if got := fs.callCount("UnfreezeVolumePoolVolume"); got != 1 {
				t.Errorf("volume unfrozen %d times, want 1", got)
			}
			if got := fs.callCount("UpdateVolumePoolVolumeIpAcls"); got != 0 {
				t.Errorf("IP ACLs updated %d times, want 0: the unfreeze set them", got)
			}
			_, err = cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"})
			expectCode(t, err, codes.OK)
			if vol, getErr := fs.Service.GetVolumePoolVolume(context.Background(), testPublishVolumeName); getErr != nil || vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
				t.Errorf("volume after the unpublish = %+v, %v; want WARM with no IP ACLs", vol, getErr)
			}
		})
	}
}

// TestControllerPublishVolume_UnfreezeAfterCallerLeft checks publishes of a COLD
// volume whose caller leaves:
//   - when ctx has already ended before unfreeze starts, :unfreeze is not
//     called and the volume's lock is released immediately so the next publish
//     unfreezes it once;
//   - when ctx ends while unfreeze runs (whether it succeeds or fails), the
//     volume's lock stays held until the unfreeze ends, blocking other calls
//     with Aborted, and the next publish sees the resulting state.
func TestControllerPublishVolume_UnfreezeAfterCallerLeft(t *testing.T) {
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	for _, tc := range []struct {
		name string
		// gone is the code of the publish whose caller leaves.
		gone codes.Code
		// prior is whether ctx ends before ControllerPublishVolume starts.
		prior bool
		// fail is whether the API refuses the first unfreeze, as for a volume
		// that the backup after its freeze still holds.
		fail bool
		// wantState is the volume's state after the first publish attempt, and
		// wantUnfreezes is how many times the volume is unfrozen in all.
		wantState     string
		wantUnfreezes int32
	}{
		{name: "the caller's context canceled before the publish", gone: codes.Canceled, prior: true, wantState: file.VolumePoolVolumeStateCold, wantUnfreezes: 1},
		{name: "the caller's deadline passed before the publish", gone: codes.DeadlineExceeded, prior: true, wantState: file.VolumePoolVolumeStateCold, wantUnfreezes: 1},
		{name: "the caller cancels while the unfreeze runs", gone: codes.Canceled, wantState: file.VolumePoolVolumeStateHot, wantUnfreezes: 1},
		{name: "the unfreeze fails after the caller's deadline passed", gone: codes.DeadlineExceeded, fail: true, wantState: file.VolumePoolVolumeStateCold, wantUnfreezes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newPublishTestController(t)
			cs.config.features.FeatureVolumePools.WarmEnabled = true
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
			var first unfreezeFunc // the fake's unfreeze
			if tc.fail {
				first = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
					return nil, status.Error(codes.FailedPrecondition, "operation op-1 failed: volume has a conflicting operation")
				}
			}
			b := blockUnfreezes(t, fs, nil, first, nil)

			ctx, expire, cancel := callerContext(t)
			if tc.prior {
				if tc.gone == codes.Canceled {
					cancel()
				} else {
					expire()
				}
			}
			published := publishAsync(ctx, cs)
			if !tc.prior {
				b.waitEntered(t, published)
				if tc.gone == codes.DeadlineExceeded {
					expire()
				} else {
					cancel()
				}
			}
			expectCode(t, receive(t, published, "the result of ControllerPublishVolume"), tc.gone)

			if tc.prior {
				// No unfreeze started and lock was released immediately.
				if got := b.calls.Load(); got != 0 {
					t.Errorf("unfreeze started %d times for already-ended caller, want 0", got)
				}
				b.release()
			} else {
				// The unfreeze still runs, and holds the volume's lock.
				b.waitStarted(t)
				expectVolumeLockedOut(t, cs, fs)
				b.release()
			}
			waitForVolumeUnlocked(t, cs, testPublishVolumeName)
			waitForUnfreezeWg(t, cs)
			if vol, err := fs.Service.GetVolumePoolVolume(context.Background(), testPublishVolumeName); err != nil || vol.State != tc.wantState {
				t.Fatalf("volume after the first unfreeze = %+v, %v; want it %s", vol, err, tc.wantState)
			}

			// The next publish returns the volume's mount point, after it
			// unfreezes the volume (again if the first unfreeze failed).
			resp, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", snw))
			expectCode(t, err, codes.OK)
			if diff := cmp.Diff(testVolumeMountPoint(t, fs), resp.GetPublishContext()); diff != "" {
				t.Errorf("PublishContext mismatch (-want +got):\n%s", diff)
			}
			if got := b.calls.Load(); got != tc.wantUnfreezes {
				t.Errorf("volume unfrozen %d times, want %d", got, tc.wantUnfreezes)
			}
			if diff := cmp.Diff([]file.VolumePoolNfsExportOptions{rw(ipA)}, testVolumeIpAcls(t, fs)); diff != "" {
				t.Errorf("IP ACLs after the publish mismatch (-want +got):\n%s", diff)
			}
			waitForUnfreezeWg(t, cs)
		})
	}
}

// TestUnfreezeVolumePoolVolume_PanicRecovery checks that a panic inside the
// detached unfreeze goroutine does not crash the controller process, releases
// the per-volume lock, and returns codes.Internal to a waiting caller.
func TestUnfreezeVolumePoolVolume_PanicRecovery(t *testing.T) {
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	t.Run("caller waiting gets Internal and lock is released", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
		fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
			panic("simulated unfreeze panic")
		}
		_, err := cs.ControllerPublishVolume(context.Background(), publishRequest("node-a", snw))
		expectCode(t, err, codes.Internal)
		if !strings.Contains(status.Convert(err).Message(), "panic while unfreezing") {
			t.Errorf("error message = %q, want panic while unfreezing", status.Convert(err).Message())
		}
		waitForUnfreezeWg(t, cs)
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published tracker recorded (node-a, %s) after panicked unfreeze", ipA)
		}
		if !cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
			t.Fatalf("volume lock was leaked after panic in unfreeze goroutine")
		}
		cs.config.volumeLocks.Release(testPublishVolumeName)
	})

	t.Run("caller leaves before panic and lock is still released", func(t *testing.T) {
		cs, fs := newWarmTestController(t)
		setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
		b := blockUnfreezes(t, fs, nil,
			func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				panic("simulated detached panic")
			}, nil)
		ctx, expire, _ := callerContext(t)
		published := publishAsync(ctx, cs)
		b.waitEntered(t, published)
		expire()
		expectCode(t, receive(t, published, "ControllerPublishVolume"), codes.DeadlineExceeded)
		b.release()
		waitForUnfreezeWg(t, cs)
		if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
			t.Errorf("published tracker recorded (node-a, %s) after panicked detached unfreeze", ipA)
		}
		if !cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
			t.Fatalf("volume lock was leaked after panic in detached unfreeze goroutine")
		}
		cs.config.volumeLocks.Release(testPublishVolumeName)
	})
}

// TestUnfreezeVolumePoolVolume_DetachedPublishedTracking checks that a detached
// unfreeze that completes after the caller leaves still records publish
// ownership so a later unpublish cleans up the deleted node's reused IP and
// transitions the volume to WARM.
func TestUnfreezeVolumePoolVolume_DetachedPublishedTracking(t *testing.T) {
	bg := context.Background()
	nodeA := testNode("node-a", internalIPs(ipA)...)
	nodeZ := testNode("node-z", internalIPs(ipA)...)
	r, client := newCachedNodeIPResolver(t, []*v1.Node{nodeA}, nodeA)
	cs, fs := newWarmTestController(t)
	cs.config.volumePoolNodes = &volumePoolNodes{ips: r}
	setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)

	b := blockUnfreezes(t, fs, nil, nil, nil)
	ctx, _, cancel := callerContext(t)
	published := publishAsync(ctx, cs)
	b.waitEntered(t, published)
	cancel()
	expectCode(t, receive(t, published, "ControllerPublishVolume"), codes.Canceled)
	b.release()
	waitForUnfreezeWg(t, cs)

	if !cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
		t.Fatalf("published tracker missing (node-a, %s) after detached unfreeze", ipA)
	}

	// Delete node-a and let live node-z reuse ipA without publishing node-z.
	if err := client.CoreV1().Nodes().Delete(bg, "node-a", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete node-a: %v", err)
	}
	if _, err := client.CoreV1().Nodes().Create(bg, nodeZ, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create node-z: %v", err)
	}
	r2, _ := newCachedNodeIPResolver(t, []*v1.Node{nodeZ}, nodeZ)
	r.lister = r2.lister
	r.nodeDeleted(nodeA)

	// Unpublishing deleted node-a still removes ipA and moves the volume to WARM.
	if _, err := cs.ControllerUnpublishVolume(bg, &csi.ControllerUnpublishVolumeRequest{VolumeId: testPublishVolumeID, NodeId: "node-a"}); err != nil {
		t.Fatalf("ControllerUnpublishVolume(node-a) error = %v", err)
	}
	vol, err := fs.Service.GetVolumePoolVolume(bg, testPublishVolumeName)
	if err != nil {
		t.Fatalf("GetVolumePoolVolume() error = %v", err)
	}
	if vol.State != file.VolumePoolVolumeStateWarm || len(vol.IpAcls) != 0 {
		t.Errorf("volume after unpublish = %+v, want WARM with empty IP ACLs", vol)
	}
	if cs.published.isPublishedToNode(testPublishVolumeName, "node-a", ipA) {
		t.Errorf("published tracker still holds node-a after HOT -> WARM")
	}
}

// TestControllerPublishVolume_UnfreezeConcurrentStateChange verifies that when
// unfreezing a COLD volume fails with a non-busy, non-allowlist
// FAILED_PRECONDITION, the controller re-reads the volume: if it moved out of
// COLD concurrently (for example, an orphaned earlier unfreeze finished and the
// volume is now HOT), it returns Aborted so the CO retries; transient re-GET
// errors propagate via volumePoolStatusError; and still-COLD volumes keep
// FailedPrecondition.
func TestControllerPublishVolume_UnfreezeConcurrentStateChange(t *testing.T) {
	ctx := context.Background()
	snw := csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

	for _, tc := range []struct {
		name        string
		unfreezeErr error
		rereadVol   *file.PoolVolume
		rereadErr   error
		wantCode    codes.Code
		wantMsg     string
		wantGets    int
	}{
		{
			name:        "COLD concurrently unfrozen to HOT (API error) returns Aborted",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", `volume "src-vol" is not in COLD state`),
			rereadVol:   &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.2.3", MountName: "share_1"},
			wantCode:    codes.Aborted,
			wantMsg:     "changed state from COLD to HOT",
			wantGets:    2,
		},
		{
			name:        "COLD concurrently unfrozen to HOT (operation error) returns Aborted",
			unfreezeErr: status.Error(codes.FailedPrecondition, "operation op-1 failed: volume is not in COLD state"),
			rereadVol:   &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateHot, IpAddress: "10.1.2.3", MountName: "share_1"},
			wantCode:    codes.Aborted,
			wantMsg:     "changed state from COLD to HOT",
			wantGets:    2,
		},
		{
			name:        "COLD concurrently moved to WARM returns Aborted",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is WARM"),
			rereadVol:   &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateWarm},
			wantCode:    codes.Aborted,
			wantMsg:     "changed state from COLD to WARM",
			wantGets:    2,
		},
		{
			name:        "COLD still COLD on re-read returns FailedPrecondition",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Pools are not enabled in location us-central1"),
			rereadVol:   &file.PoolVolume{Name: testPublishVolumeName, State: file.VolumePoolVolumeStateCold},
			wantCode:    codes.FailedPrecondition,
			wantGets:    2,
		},
		{
			name:        "re-read transient 503 error propagates Internal",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is not COLD"),
			rereadErr:   file.FakeVolumePoolError(http.StatusServiceUnavailable, "UNAVAILABLE", "backend unavailable"),
			wantCode:    codes.Internal,
			wantGets:    2,
		},
		{
			name:        "re-read 404 propagates NotFound",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume deleted"),
			rereadErr:   file.FakeVolumePoolError(http.StatusNotFound, "NOT_FOUND", "not found"),
			wantCode:    codes.NotFound,
			wantGets:    2,
		},
		{
			name:        "re-read nil volume returns Internal",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "volume is not COLD"),
			rereadVol:   nil,
			wantCode:    codes.Internal,
			wantGets:    2,
		},
		{
			name:        "allowlist FAILED_PRECONDITION skips re-read and keeps hint",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "Volume Freeze and Thaw APIs are not enabled"),
			wantCode:    codes.FailedPrecondition,
			wantMsg:     volumePoolFreezeThawAllowlistHint,
			wantGets:    1,
		},
		{
			name:        "busy FAILED_PRECONDITION skips re-read and returns Aborted",
			unfreezeErr: file.FakeVolumePoolError(http.StatusBadRequest, "FAILED_PRECONDITION", "has an ongoing operation"),
			wantCode:    codes.Aborted,
			wantGets:    1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, fs := newWarmTestController(t)
			setTestVolumeState(t, fs, file.VolumePoolVolumeStateCold)
			getCount := 0
			fs.getVolume = func(_ context.Context, name string) (*file.PoolVolume, error) {
				getCount++
				if getCount == 1 {
					return &file.PoolVolume{Name: name, State: file.VolumePoolVolumeStateCold}, nil
				}
				return tc.rereadVol, tc.rereadErr
			}
			fs.unfreeze = func(context.Context, string, []file.VolumePoolNfsExportOptions) (*file.PoolVolume, error) {
				return nil, tc.unfreezeErr
			}

			_, err := cs.ControllerPublishVolume(ctx, publishRequest("node-a", snw))
			expectCode(t, err, tc.wantCode)
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message = %q, want it to contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if got := fs.calls["GetVolumePoolVolume"]; got != tc.wantGets {
				t.Errorf("GetVolumePoolVolume called %d times, want %d", got, tc.wantGets)
			}
			waitForUnfreezeWg(t, cs)
			if !cs.config.volumeLocks.TryAcquire(testPublishVolumeName) {
				t.Errorf("volume lock leaked after failed unfreeze")
			}
		})
	}
}
