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

package file

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// TestFakeVolumePoolConcurrentStateChanges runs the fake's Volume Pool calls
// for several volumes at once, as the driver does when unfreezes outlive the
// calls that started them, so that the race detector catches a call that
// doesn't take volumePoolMu. It also checks that every unfreeze and every
// WARM to HOT update binds a share that no volume had before.
func TestFakeVolumePoolConcurrentStateChanges(t *testing.T) {
	const pool = "projects/test-project/locations/us-central1/volumePools/test-pool"
	const volumes = 8
	ctx := context.Background()
	s, err := NewFakeService()
	if err != nil {
		t.Fatalf("NewFakeService() error = %v", err)
	}
	nodeACLs := []VolumePoolNfsExportOptions{testVolumePoolNodeACL}
	var names []string
	for i := range volumes {
		vol, err := s.CreateVolumePoolVolume(ctx, pool, fmt.Sprintf("vol-%d", i), 0)
		if err != nil {
			t.Fatalf("CreateVolumePoolVolume() error = %v", err)
		}
		if _, err := s.UpdateVolumePoolVolumeState(ctx, vol.Name, VolumePoolVolumeStateCold, nil); err != nil {
			t.Fatalf("UpdateVolumePoolVolumeState(COLD) error = %v", err)
		}
		names = append(names, vol.Name)
	}

	mountNames := make(chan string, 2*volumes)
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := FakeSetVolumePoolVolumeBusy(s, name, true); err != nil {
				t.Errorf("FakeSetVolumePoolVolumeBusy(%s, true) error = %v", name, err)
				return
			}
			if _, err := s.UnfreezeVolumePoolVolume(ctx, name, nodeACLs); !IsFailedPreconditionErr(err) {
				t.Errorf("UnfreezeVolumePoolVolume(%s) of a busy volume error = %v, want HTTP 400 FAILED_PRECONDITION", name, err)
			}
			if err := FakeSetVolumePoolVolumeBusy(s, name, false); err != nil {
				t.Errorf("FakeSetVolumePoolVolumeBusy(%s, false) error = %v", name, err)
				return
			}
			unfrozen, err := s.UnfreezeVolumePoolVolume(ctx, name, nodeACLs)
			if err != nil {
				t.Errorf("UnfreezeVolumePoolVolume(%s) error = %v", name, err)
				return
			}
			mountNames <- unfrozen.MountName
			if _, err := s.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateWarm, nil); err != nil {
				t.Errorf("UpdateVolumePoolVolumeState(%s, WARM) error = %v", name, err)
				return
			}
			hot, err := s.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateHot, nodeACLs)
			if err != nil {
				t.Errorf("UpdateVolumePoolVolumeState(%s, HOT) error = %v", name, err)
				return
			}
			mountNames <- hot.MountName
			if _, err := s.UpdateVolumePoolVolumeIpAcls(ctx, name, nil); err != nil {
				t.Errorf("UpdateVolumePoolVolumeIpAcls(%s) error = %v", name, err)
			}
			if _, err := s.UpdateVolumePoolVolumeState(ctx, name, VolumePoolVolumeStateCold, nil); err != nil {
				t.Errorf("UpdateVolumePoolVolumeState(%s, COLD) error = %v", name, err)
			}
			if _, err := s.GetVolumePoolVolume(ctx, name); err != nil {
				t.Errorf("GetVolumePoolVolume(%s) error = %v", name, err)
			}
			if err := s.DeleteVolumePoolVolume(ctx, name); err != nil {
				t.Errorf("DeleteVolumePoolVolume(%s) error = %v", name, err)
			}
		}()
	}
	wg.Wait()
	close(mountNames)

	seen := map[string]bool{}
	for name := range mountNames {
		if seen[name] {
			t.Errorf("mount name %s was bound more than once", name)
		}
		seen[name] = true
	}
	if len(seen) != 2*volumes {
		t.Errorf("got %d distinct mount names, want %d", len(seen), 2*volumes)
	}
}
