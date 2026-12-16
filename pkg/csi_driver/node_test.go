/*
Copyright 2018 The Kubernetes Authors.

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
	"errors"
	"fmt"
	"io/ioutil"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apiError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	mount "k8s.io/mount-utils"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/metadata"
	lockrelease "sigs.k8s.io/gcp-filestore-csi-driver/pkg/releaselock"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

var (
	testVolumeCapability = &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}
	testVolumeAttributes = map[string]string{
		attrIP:     "1.1.1.1",
		attrVolume: "test-volume",
	}
	testMultishareVolumeAttributes = map[string]string{
		attrIP: "1.1.1.1",
	}
	testLockReleaseVolumeAttributes = map[string]string{
		attrIP:                 "1.1.1.1",
		attrVolume:             "vol1",
		attrSupportLockRelease: "true",
	}
	testLockReleaseMultishareVolumeAttributes = map[string]string{
		attrIP:                 "1.1.1.1",
		attrSupportLockRelease: "true",
	}
	testDevice = "1.1.1.1:/test-volume"

	testWindowsValidPath = "C:\\test"
	testWindowsSecrets   = map[string]string{
		optionSmbUser:     "foo",
		optionSmbPassword: "bar",
	}
	testWindowsDevice = "\\\\1.1.1.1\\test-volume"
)

type nodeServerTestEnv struct {
	ns csi.NodeServer
	fm *mount.FakeMounter
}

func initTestNodeServer(t *testing.T) *nodeServerTestEnv {
	// TODO: make a constructor in FakeMmounter library
	mounter := &mount.FakeMounter{MountPoints: []mount.MountPoint{}}
	metaserice, err := metadata.NewFakeService()
	if err != nil {
		t.Fatalf("Failed to init metadata service")
	}
	ns, err := newNodeServer(initTestDriver(t), mounter, metaserice, &GCFSDriverFeatureOptions{FeatureLockRelease: &FeatureLockRelease{}})
	if err != nil {
		t.Fatalf("Failed to create node server: %v", err)
	}
	return &nodeServerTestEnv{
		ns: ns,
		fm: mounter,
	}
}

func initTestNodeServerWithKubeClient(t *testing.T, client kubernetes.Interface) *nodeServer {
	mounter := &mount.FakeMounter{MountPoints: []mount.MountPoint{}}
	metaserice, err := metadata.NewFakeService()
	if err != nil {
		t.Fatalf("Failed to init metadata service")
	}
	return &nodeServer{
		driver:                initTestDriver(t),
		mounter:               mounter,
		metaService:           metaserice,
		volumeLocks:           util.NewVolumeLocks(),
		lockReleaseController: lockrelease.NewControllerBuilder().WithClient(client).Build(),
		features:              &GCFSDriverFeatureOptions{FeatureLockRelease: &FeatureLockRelease{Enabled: true}},
	}
}

func TestNodePublishVolume(t *testing.T) {
	defaultPerm := os.FileMode(0750) + os.ModeDir

	// Setup mount target path
	base, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	testTargetPath := filepath.Join(base, "mount")
	if err = os.MkdirAll(testTargetPath, defaultPerm); err != nil {
		t.Fatalf("failed to setup target path: %v", err)
	}
	stagingTargetPath := filepath.Join(base, "staging")
	defer os.RemoveAll(base)
	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodePublishVolumeRequest
		actions       []mount.FakeAction
		expectedMount *mount.MountPoint
		expectErr     bool
	}{
		{
			name:      "empty request",
			req:       &csi.NodePublishVolumeRequest{},
			expectErr: true,
		},
		{
			name: "volid request not already mounted",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testVolumeAttributes,
			},
			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind"}},
		},
		{
			name:   "volid request already mounted",
			mounts: []mount.MountPoint{{Device: "/test-device", Path: testTargetPath}},
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testVolumeAttributes,
			},
			expectedMount: &mount.MountPoint{Device: "/test-device", Path: testTargetPath},
		},
		{
			name: "valid request with user mount options",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: []string{"foo", "bar"},
						},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				VolumeContext: testVolumeAttributes,
			},
			actions: []mount.FakeAction{{Action: mount.FakeActionMount}},

			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind", "foo", "bar"}},
		},
		{
			name: "valid request read only",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testVolumeAttributes,
				Readonly:          true,
			},
			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind", "ro"}},
		},
		{
			name: "empty target path",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "empty staging target path",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    testVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "invalid volume capability",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:      testVolumeID,
				TargetPath:    testTargetPath,
				VolumeContext: testVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "invalid volume attribute",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			},
			expectErr: true,
		},
		// multishare
		{
			name: "multishare volid request not already mounted",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testMultishareVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testMultishareVolumeAttributes,
			},
			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind"}},
		},
		{
			name:   "multishare volid request already mounted",
			mounts: []mount.MountPoint{{Device: "/test-device", Path: testTargetPath}},
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testMultishareVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testMultishareVolumeAttributes,
			},
			expectedMount: &mount.MountPoint{Device: "/test-device", Path: testTargetPath},
		},
		{
			name: "multishare volid request with user mount options",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testMultishareVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: []string{"foo", "bar"},
						},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				VolumeContext: testMultishareVolumeAttributes,
			},
			actions: []mount.FakeAction{{Action: mount.FakeActionMount}},

			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind", "foo", "bar"}},
		},
		{
			name: "multishare volid request read only",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testMultishareVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testMultishareVolumeAttributes,
				Readonly:          true,
			},
			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind", "ro"}},
		},
		{
			name: "multishare volid empty target path",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testMultishareVolumeID,
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testMultishareVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "multishare volid empty staging target path",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testMultishareVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    testMultishareVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "multishare volid invalid volume capability",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:      testMultishareVolumeID,
				TargetPath:    testTargetPath,
				VolumeContext: testMultishareVolumeAttributes,
			},
			expectErr: true,
		},
		{
			name: "multishare volid invalid volume attribute",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testMultishareVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			},
			expectErr: true,
		},
		{
			name: "valid request with mountOptions in VolumeContext",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				TargetPath:        testTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					attrIP:           "1.1.1.1",
					attrVolume:       "test-volume",
					attrMountOptions: "noatime,nodiratime",
				},
			},
			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: stagingTargetPath, Path: testTargetPath, Type: "nfs", Opts: []string{"bind", "noatime,nodiratime"}},
		},
		// TODO: Revisit this (https://github.com/kubernetes-sigs/gcp-filestore-csi-driver/issues/47).
		// {
		// 	name: "target path doesn't exist",
		// 	req: &csi.NodePublishVolumeRequest{
		// 		VolumeId:         testVolumeID,
		// 		TargetPath:       "/node-publish-test-not-exists",
		// 		VolumeCapability: testVolumeCapability,
		// 		VolumeContext:    testVolumeAttributes,
		// 	},
		// 	expectErr: true,
		// },
		// TODO add a test case for mount failure.
		// need to modify FakeMounter to be able to fail the mount call (and unmount)
	}

	for _, test := range cases {
		testEnv := initTestNodeServer(t)
		if test.mounts != nil {
			testEnv.fm.MountPoints = test.mounts
		}

		_, err = testEnv.ns.NodePublishVolume(context.TODO(), test.req)
		if !test.expectErr && err != nil {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if test.expectErr && err == nil {
			t.Errorf("test %q failed: got success", test.name)
		}

		validateMountPoint(t, test.name, testEnv.fm, test.expectedMount)
		// TODO: ValidateMountActions if possible.
	}
}

// TODO: Revisit windows tests
func testWindowsNodePublishVolume(t *testing.T) {
	defaultPerm := os.FileMode(0750) + os.ModeDir
	defaultOsString := goOs

	// Setup mount target path
	base, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	testTargetPath := filepath.Join(base, "mount")
	if err = os.MkdirAll(testTargetPath, defaultPerm); err != nil {
		t.Fatalf("failed to setup target path: %v", err)
	}
	defer os.RemoveAll(base)

	goOs = "windows"

	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodePublishVolumeRequest
		actions       []mount.FakeAction
		expectedMount *mount.MountPoint
		expectErr     bool
	}{
		// TODO: enable this test after https://github.com/kubernetes/kubernetes/issues/81609

		// {
		// 	name:     "windows target path does exist",
		// 	req: &csi.NodePublishVolumeRequest{
		// 		VolumeId:         testVolumeID,
		// 		TargetPath:       testTargetPath,
		// 		VolumeCapability: testVolumeCapability,
		// 		VolumeAttributes: testVolumeAttributes,
		// 		NodePublishSecrets: testWindowsSecrets
		// 	},
		// 	expectErr: true,
		// },
		{
			name: "windows target path doesn't exist",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testWindowsValidPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    testVolumeAttributes,
				Secrets:          testWindowsSecrets,
			},

			actions:       []mount.FakeAction{{Action: mount.FakeActionMount}},
			expectedMount: &mount.MountPoint{Device: testWindowsDevice, Path: testWindowsValidPath, Type: "cifs", Opts: []string{"foo", "bar"}},
		},
		{
			name: "windows no user",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testWindowsValidPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    testVolumeAttributes,
				Secrets: map[string]string{
					optionSmbPassword: "bar",
				},
			},
			expectErr: true,
		},
		{
			name: "windows no password",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testWindowsValidPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    testVolumeAttributes,
				Secrets: map[string]string{
					optionSmbUser: "foo",
				},
			},
			expectErr: true,
		},
	}

	for _, test := range cases {
		testEnv := initTestNodeServer(t)
		if test.mounts != nil {
			testEnv.fm.MountPoints = test.mounts
		}

		_, err = testEnv.ns.NodePublishVolume(context.TODO(), test.req)
		if !test.expectErr && err != nil {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if test.expectErr && err == nil {
			t.Errorf("test %q failed: got success", test.name)
		}

		validateMountPoint(t, test.name, testEnv.fm, test.expectedMount)
		// TODO: ValidateMountActions if possible.
	}
	goOs = defaultOsString
}

func TestNodeUnpublishVolume(t *testing.T) {
	defaultPerm := os.FileMode(0750) + os.ModeDir

	// Setup mount target path
	base, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	defer os.RemoveAll(base)
	testTargetPath := filepath.Join(base, "mount")
	if err = os.MkdirAll(testTargetPath, defaultPerm); err != nil {
		t.Fatalf("failed to setup target path: %v", err)
	}

	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodeUnpublishVolumeRequest
		actions       []mount.FakeAction
		expectedMount *mount.MountPoint
		expectErr     bool
	}{
		{
			name:   "successful unmount",
			mounts: []mount.MountPoint{{Device: testDevice, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			actions: []mount.FakeAction{{Action: mount.FakeActionUnmount}},
		},
		{
			name: "empty target path",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId: testVolumeID,
			},
			expectErr: true,
		},
		{
			name: "dir doesn't exist",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: "/node-unpublish-dir-not-exists",
			},
		},
		{
			name: "dir not mounted",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
		},
		// TODO:
		// mount check failed
		// unmount failed
	}

	for _, test := range cases {
		testEnv := initTestNodeServer(t)
		if test.mounts != nil {
			testEnv.fm.MountPoints = test.mounts
		}

		_, err = testEnv.ns.NodeUnpublishVolume(context.TODO(), test.req)
		if !test.expectErr && err != nil {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if test.expectErr && err == nil {
			t.Errorf("test %q failed: got success", test.name)
		}

		validateMountPoint(t, test.name, testEnv.fm, test.expectedMount)
		// TODO: ValidateMountActions if possible.
	}
}

func TestValidateVolumeAttributes(t *testing.T) {
	cases := []struct {
		name      string
		attrs     map[string]string
		expectErr bool
	}{
		{
			name: "valid attributes",
			attrs: map[string]string{
				attrIP:     "1.1.1.1",
				attrVolume: "vol1",
			},
		},
		{
			name: "invalid ip",
			attrs: map[string]string{
				attrVolume: "vol1",
			},
			expectErr: true,
		},
		{
			name: "invalid volume",
			attrs: map[string]string{
				attrIP: "1.1.1.1",
			},
			expectErr: true,
		},
	}

	for _, test := range cases {
		err := validateVolumeAttributes(test.attrs)
		if !test.expectErr && err != nil {
			t.Errorf("test %q failed: %v", test.name, err)
		}
		if test.expectErr && err == nil {
			t.Errorf("test %q failed: got success", test.name)
		}
	}
}

// TODO
func TestNodeGetId(t *testing.T) {
}

// TODO
func TestNodeGetInfo(t *testing.T) {
}

// TODO
func TestNodeGetCapabilities(t *testing.T) {
}

func TestNodeGetVolumeStats(t *testing.T) {
	testEnv := initTestNodeServer(t)
	ns := testEnv.ns

	// Setup mount target path
	tempDir, err := ioutil.TempDir("", "ngvs")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	defer os.RemoveAll(tempDir)
	targetPath := filepath.Join(tempDir, "mount")
	stagingPath := filepath.Join(tempDir, "staging")

	req := &csi.NodePublishVolumeRequest{
		VolumeId:          testVolumeID,
		TargetPath:        targetPath,
		StagingTargetPath: stagingPath,
		Readonly:          false,
		VolumeCapability:  testVolumeCapability,
		VolumeContext:     testVolumeAttributes,
	}
	_, err = ns.NodePublishVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("Failed to set up test by publishing default vol: %v", err)
	}

	testCases := []struct {
		name       string
		volumeID   string
		volumePath string
		expectErr  bool
	}{
		{
			name:       "normal",
			volumeID:   testVolumeID,
			volumePath: targetPath,
		},
		{
			name:       "no vol id",
			volumePath: targetPath,
			expectErr:  true,
		},
		{
			name:      "no vol path",
			volumeID:  testVolumeID,
			expectErr: true,
		},
		{
			name:       "bad vol path",
			volumeID:   testVolumeID,
			volumePath: "/mnt/fake",
			expectErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := &csi.NodeGetVolumeStatsRequest{
				VolumeId:   tc.volumeID,
				VolumePath: tc.volumePath,
			}
			_, err := ns.NodeGetVolumeStats(context.Background(), req)
			if err != nil && !tc.expectErr {
				t.Fatalf("Got unexpected err: %v", err)
			}
			if err == nil && tc.expectErr {
				t.Fatal("Did not get error but expected one")
			}
		})
	}

}

func validateMountPoint(t *testing.T, name string, fm *mount.FakeMounter, e *mount.MountPoint) {
	if e == nil {
		if len(fm.MountPoints) != 0 {
			t.Errorf("test %q failed: got mounts %+v, expected none", name, fm.MountPoints)
		}
		return
	}

	if mLen := len(fm.MountPoints); mLen != 1 {
		t.Errorf("test %q failed: got %v mounts(%+v), expected %v", name, mLen, fm.MountPoints, 1)
		return
	}

	a := &fm.MountPoints[0]
	if a.Device != e.Device {
		t.Errorf("test %q failed: got device %q, expected %q", name, a.Device, e.Device)
	}
	if a.Path != e.Path {
		t.Errorf("test %q failed: got path %q, expected %q", name, a.Path, e.Path)
	}
	if a.Type != e.Type {
		t.Errorf("test %q failed: got type %q, expected %q", name, a.Type, e.Type)
	}

	// TODO: why does DeepEqual not work???
	aLen := len(a.Opts)
	eLen := len(e.Opts)
	if aLen != eLen {
		t.Errorf("test %q failed: got opts length %v, expected %v", name, aLen, eLen)
	} else {
		for i := range a.Opts {
			aOpt := a.Opts[i]
			eOpt := e.Opts[i]
			if aOpt != eOpt {
				t.Errorf("test %q failed: got opt %q, expected %q", name, aOpt, eOpt)
			}
		}
	}
}

type FakeBlockingMounter struct {
	*mount.FakeMounter
	// 'OperationUnblocker' channel is used to block the execution of the respective function using it. This is done by sending a channel of empty struct over 'OperationUnblocker' channel, and wait until the tester gives a go-ahead to proceed further in the execution of the function.
	OperationUnblocker chan chan struct{}
}

func NewFakeBlockingMounter(operationUnblocker chan chan struct{}) *FakeBlockingMounter {
	return &FakeBlockingMounter{
		FakeMounter:        &mount.FakeMounter{MountPoints: []mount.MountPoint{}},
		OperationUnblocker: operationUnblocker,
	}
}

func (m *FakeBlockingMounter) Mount(source string, target string, fstype string, options []string) error {
	execute := make(chan struct{})
	m.OperationUnblocker <- execute
	<-execute
	return m.FakeMounter.Mount(source, target, fstype, options)
}

func initBlockingTestNodeServer(t *testing.T, operationUnblocker chan chan struct{}) *nodeServerTestEnv {
	mounter := NewFakeBlockingMounter(operationUnblocker)
	metaserice, err := metadata.NewFakeService()
	if err != nil {
		t.Fatalf("Failed to init metadata service")
	}
	featureOptions := &GCFSDriverFeatureOptions{
		FeatureLockRelease:  &FeatureLockRelease{},
		FeatureNFSv4Support: &FeatureNFSv4Support{},
	}
	ns, err := newNodeServer(initTestDriver(t), mounter, metaserice, featureOptions)
	if err != nil {
		t.Fatalf("Failed to create node server: %v", err)
	}
	return &nodeServerTestEnv{
		ns: ns,
		fm: nil,
	}
}

type NodeRequestConfig struct {
	NodePublishReq   *csi.NodePublishVolumeRequest
	NodeUnpublishReq *csi.NodeUnpublishVolumeRequest
	NodeStageReq     *csi.NodeStageVolumeRequest
	NodeUnstageReq   *csi.NodeUnstageVolumeRequest
}

func TestConcurrentMounts(t *testing.T) {
	// A channel of size 1 is sufficient, because the caller of runRequest() in below steps immediately blocks and retrieves the channel of empty struct from 'operationUnblocker' channel. The test steps are such that, atmost one function pushes items on the 'operationUnblocker' channel, to indicate that the function is blocked and waiting for a signal to proceed futher in the execution.
	operationUnblocker := make(chan chan struct{}, 1)
	ns := initBlockingTestNodeServer(t, operationUnblocker)
	basePath, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	stagingTargetPath := filepath.Join(basePath, "staging")
	targetPath1 := filepath.Join(basePath, "target1")
	targetPath2 := filepath.Join(basePath, "target2")

	runRequest := func(req *NodeRequestConfig) <-chan error {
		resp := make(chan error)
		go func() {
			var err error
			if req.NodePublishReq != nil {
				_, err = ns.ns.NodePublishVolume(context.Background(), req.NodePublishReq)
			} else if req.NodeUnpublishReq != nil {
				_, err = ns.ns.NodeUnpublishVolume(context.Background(), req.NodeUnpublishReq)
			} else if req.NodeStageReq != nil {
				_, err = ns.ns.NodeStageVolume(context.Background(), req.NodeStageReq)
			} else if req.NodeUnstageReq != nil {
				_, err = ns.ns.NodeUnstageVolume(context.Background(), req.NodeUnstageReq)
			}
			resp <- err
		}()
		return resp
	}

	// Node stage blocked after lock acquire.
	resp := runRequest(&NodeRequestConfig{
		NodeStageReq: &csi.NodeStageVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     testVolumeAttributes,
		},
	})
	nodestageOpUnblocker := <-operationUnblocker

	// Same volume ID node stage should fail to acquire lock and return Aborted error.
	stageResp2 := runRequest(&NodeRequestConfig{
		NodeStageReq: &csi.NodeStageVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     testVolumeAttributes,
		},
	})
	ValidateExpectedError(t, stageResp2, operationUnblocker, codes.Aborted)

	// Same volume ID node unstage should fail to acquire lock and return Aborted error.
	unstageResp := runRequest(&NodeRequestConfig{
		NodeUnstageReq: &csi.NodeUnstageVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
		},
	})
	ValidateExpectedError(t, unstageResp, operationUnblocker, codes.Aborted)

	// Unblock first node stage. Success expected.
	nodestageOpUnblocker <- struct{}{}
	if err := <-resp; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	// Node publish blocked after lock acquire on the 'targetPath1'.
	targetPath1Publishresp := runRequest(&NodeRequestConfig{
		NodePublishReq: &csi.NodePublishVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
			TargetPath:        targetPath1,
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     testVolumeAttributes,
		},
	})
	nodepublishOpTargetPath1Unblocker := <-operationUnblocker

	// Node publish for the same target path should fail to acquire lock and return Aborted error.
	targetPath1Publishresp2 := runRequest(&NodeRequestConfig{
		NodePublishReq: &csi.NodePublishVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
			TargetPath:        targetPath1,
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     testVolumeAttributes,
		},
	})
	ValidateExpectedError(t, targetPath1Publishresp2, operationUnblocker, codes.Aborted)

	// Node unpublish for the same target path should fail to acquire lock and return Aborted error.
	targetPath1Unpublishresp := runRequest(&NodeRequestConfig{
		NodeUnpublishReq: &csi.NodeUnpublishVolumeRequest{
			VolumeId:   testVolumeID,
			TargetPath: targetPath1,
		},
	})
	ValidateExpectedError(t, targetPath1Unpublishresp, operationUnblocker, codes.Aborted)

	// Node publish succeeds for a second target path 'targetPath2'.
	targetPath2Publishresp2 := runRequest(&NodeRequestConfig{
		NodePublishReq: &csi.NodePublishVolumeRequest{
			VolumeId:          testVolumeID,
			StagingTargetPath: stagingTargetPath,
			TargetPath:        targetPath2,
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     testVolumeAttributes,
		},
	})
	nodepublishOpTargetPath2Unblocker := <-operationUnblocker
	nodepublishOpTargetPath2Unblocker <- struct{}{}
	if err := <-targetPath2Publishresp2; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	// Node unpublish succeeds for second target path.
	targetPath2Unpublishresp := runRequest(&NodeRequestConfig{
		NodeUnpublishReq: &csi.NodeUnpublishVolumeRequest{
			VolumeId:   testVolumeID,
			TargetPath: targetPath2,
		},
	})
	if err := <-targetPath2Unpublishresp; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	// Unblock first node publish, and success expected.
	nodepublishOpTargetPath1Unblocker <- struct{}{}
	if err := <-targetPath1Publishresp; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestNodeStageVolumeUpdateLockInfo(t *testing.T) {
	basePath, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	stagingTargetPath := filepath.Join(basePath, "staging")
	cases := []struct {
		name       string
		req        *csi.NodeStageVolumeRequest
		existingCM *corev1.ConfigMap
		expectedCM *corev1.ConfigMap
		expectErr  bool
	}{
		{
			name: "non enterprise tier filestore instance",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testVolumeAttributes,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
		},
		{
			name: "configmap not found for the current node",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID, //us-central1-c/test-csi/vol1
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testLockReleaseVolumeAttributes,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node-1",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.1234567.127_0_0_2": "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
		},
		{
			name: "configmap for the current node exists",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID, //us-central1-c/test-csi/vol1
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testLockReleaseVolumeAttributes,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1.test-filestore.test-share.123456.192_168_1_1": "192.168.92.0",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1.test-filestore.test-share.123456.192_168_1_1": "192.168.92.0",
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1":             "1.1.1.1",
				},
			},
		},
		{
			name: "configmap for the current node exists, key already exists",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID, //us-central1-c/test-csi/vol1
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     testLockReleaseVolumeAttributes,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
		},
	}
	for _, test := range cases {
		client := fake.NewSimpleClientset(test.existingCM)
		server := initTestNodeServerWithKubeClient(t, client)
		ctx := context.Background()
		err := server.nodeStageVolumeUpdateLockInfo(ctx, test.req)
		if gotExpected := gotExpectedError(test.name, test.expectErr, err); gotExpected != nil {
			t.Fatal(gotExpected)
		}
		cm, err := client.CoreV1().ConfigMaps(test.expectedCM.Namespace).Get(ctx, test.expectedCM.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("test %q failed: unexpected error %v", test.name, err)
		}
		if diff := cmp.Diff(test.expectedCM, cm); diff != "" {
			t.Errorf("test %q failed: unexpected diff (-want +got):\n%s", test.name, diff)
		}
	}
}

func TestNodeStageVolume_AppendsMountOptions(t *testing.T) {
	testEnv := initTestNodeServer(t)
	attr := map[string]string{
		attrIP:           "10.0.0.1",
		attrVolume:       "vol1",
		attrMountOptions: "hard,intr",
	}
	req := &csi.NodeStageVolumeRequest{
		VolumeId:          "vol-test",
		StagingTargetPath: "/tmp/stage",
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
		VolumeContext: attr,
	}

	_, err := testEnv.ns.NodeStageVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("NodeStageVolume failed: %v", err)
	}

	fm := testEnv.fm
	if len(fm.MountPoints) == 0 {
		t.Fatalf("expected a mount call")
	}
	found := false
	for _, mp := range fm.MountPoints {
		for _, opt := range mp.Opts {
			if opt == "hard,intr" {
				found = true
				break
			}
		}
	}
	if !found {
		t.Errorf("expected mount options 'hard,intr' to be present in mount call")
	}
}

const testVolumePoolVolumeID = "volumepool://test-project/us-central1/my-pool/volumes/test-vol?ip=10.1.1.1"

func TestShouldApplyVolumePoolNFSv3DefaultMountOptions(t *testing.T) {
	tests := []struct {
		name     string
		volumeID string
		attr     map[string]string
		options  []string
		want     bool
	}{
		{
			name:     "VolumePool, protocol NFS_V3, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     true,
		},
		{
			name:     "VolumePool, protocol omitted, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{},
			want:     true,
		},
		{
			name:     "VolumePool, nil volume context, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     nil,
			want:     true,
		},
		{
			name:     "VolumePool, protocol empty string, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: ""},
			want:     true,
		},
		{
			name:     "VolumePool, protocol lowercase nfs_v3, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: "nfs_v3"},
			want:     true,
		},
		{
			name:     "VolumePool, protocol mixed case Nfs_V3, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: "Nfs_V3"},
			want:     true,
		},
		{
			name:     "VolumePool, protocol NFS_V4_1, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: v4_1FileProtocol},
			want:     false,
		},
		{
			name:     "VolumePool, protocol lowercase nfs_v4_1, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: "nfs_v4_1"},
			want:     false,
		},
		{
			name:     "VolumePool, unknown protocol, no options",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: "SMB"},
			want:     false,
		},
		{
			name:     "VolumePool, protocol NFS_V3, user options present",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			options:  []string{"nconnect=8"},
			want:     false,
		},
		{
			name:     "VolumePool, protocol omitted, user options present",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{},
			options:  []string{"vers=4.1"},
			want:     false,
		},
		{
			name:     "VolumePool, empty (non-nil) options slice",
			volumeID: testVolumePoolVolumeID,
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			options:  []string{},
			want:     true,
		},
		{
			name:     "Instance volume, protocol NFS_V3, no options",
			volumeID: testVolumeID,
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     false,
		},
		{
			name:     "Instance volume, protocol omitted, no options",
			volumeID: testVolumeID,
			attr:     map[string]string{},
			want:     false,
		},
		{
			name:     "Multishare volume, protocol NFS_V3, no options",
			volumeID: "modeMultishare/test-prefix/test-project/us-central1/test-instance/test-share",
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     false,
		},
		{
			name:     "Empty volume ID",
			volumeID: "",
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     false,
		},
		{
			name:     "volumepool substring not at prefix",
			volumeID: "modeInstance/volumepool://x",
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     false,
		},
		{
			name:     "VolumePool mixed-case scheme prefix",
			volumeID: "VolumePool://test-project/us-central1/my-pool/volumes/test-vol?ip=10.1.1.1",
			attr:     map[string]string{attrFileProtocol: v3FileProtocol},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldApplyVolumePoolNFSv3DefaultMountOptions(tc.volumeID, tc.attr, tc.options); got != tc.want {
				t.Errorf("shouldApplyVolumePoolNFSv3DefaultMountOptions(%q, %v, %v) = %v, want %v", tc.volumeID, tc.attr, tc.options, got, tc.want)
			}
		})
	}
}

func TestVolumePoolNFSv3DefaultMountOptions(t *testing.T) {
	want := []string{"vers=3", "proto=tcp", "mountproto=tcp"}
	got := volumePoolNFSv3DefaultMountOptions()
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("volumePoolNFSv3DefaultMountOptions() mismatch (-want +got):\n%s", diff)
	}

	// Mutating a returned slice must not affect later calls.
	got[0] = "vers=4.1"
	got = append(got, "nolock")
	if diff := cmp.Diff(want, volumePoolNFSv3DefaultMountOptions()); diff != "" {
		t.Errorf("volumePoolNFSv3DefaultMountOptions() changed after caller mutation (-want +got):\n%s", diff)
	}
}

func TestNodeStageVolume_VolumePoolMountOptions(t *testing.T) {
	expectedDevice := "10.1.1.1:/vol1"
	defaultOpts := []string{"vers=3", "proto=tcp", "mountproto=tcp"}

	tests := []struct {
		name              string
		volumeID          string
		mountFlags        []string
		volumeContext     map[string]string
		enableNFSv4       bool
		expectedMountOpts []string
	}{
		// Defaults are applied.
		{
			name:              "VolumePool NFS_V3, NFSv4 feature disabled: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			expectedMountOpts: defaultOpts,
		},
		{
			name:              "VolumePool NFS_V3, NFSv4 feature enabled: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			enableNFSv4:       true,
			expectedMountOpts: defaultOpts,
		},
		{
			name:              "VolumePool protocol omitted, NFSv4 feature disabled: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1"},
			expectedMountOpts: defaultOpts,
		},
		{
			name:              "VolumePool protocol omitted, NFSv4 feature enabled: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1"},
			enableNFSv4:       true,
			expectedMountOpts: defaultOpts,
		},
		{
			name:              "VolumePool lowercase nfs_v3: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: "nfs_v3"},
			expectedMountOpts: defaultOpts,
		},
		{
			name:              "VolumePool empty mount-options parameter: defaults applied",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol, attrMountOptions: ""},
			expectedMountOpts: defaultOpts,
		},
		// User options are respected as-is.
		{
			name:              "VolumePool respects StorageClass.mountOptions (MountFlags)",
			volumeID:          testVolumePoolVolumeID,
			mountFlags:        []string{"vers=3", "nolock"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			expectedMountOpts: []string{"vers=3", "nolock"},
		},
		{
			name:              "VolumePool respects StorageClass.parameters[mount-options] (attrMountOptions)",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol, attrMountOptions: "nconnect=8,rsize=1048576,wsize=1048576"},
			expectedMountOpts: []string{"nconnect=8,rsize=1048576,wsize=1048576"},
		},
		{
			name:              "VolumePool respects both MountFlags and attrMountOptions",
			volumeID:          testVolumePoolVolumeID,
			mountFlags:        []string{"nolock"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol, attrMountOptions: "nconnect=8"},
			expectedMountOpts: []string{"nolock", "nconnect=8"},
		},
		{
			name:              "VolumePool protocol omitted respects MountFlags",
			volumeID:          testVolumePoolVolumeID,
			mountFlags:        []string{"hard"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1"},
			expectedMountOpts: []string{"hard"},
		},
		{
			name:              "VolumePool NFS_V3 with NFSv4 feature enabled respects MountFlags",
			volumeID:          testVolumePoolVolumeID,
			mountFlags:        []string{"hard"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			enableNFSv4:       true,
			expectedMountOpts: []string{"hard"},
		},
		// NFSv4.1 never gets NFSv3 defaults.
		{
			name:              "VolumePool NFS_V4_1, NFSv4 feature enabled: no defaults",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v4_1FileProtocol},
			enableNFSv4:       true,
			expectedMountOpts: []string{},
		},
		{
			name:              "VolumePool NFS_V4_1, NFSv4 feature disabled: no defaults",
			volumeID:          testVolumePoolVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v4_1FileProtocol},
			expectedMountOpts: []string{},
		},
		{
			name:              "VolumePool NFS_V4_1 respects MountFlags",
			volumeID:          testVolumePoolVolumeID,
			mountFlags:        []string{"vers=4.1"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v4_1FileProtocol},
			enableNFSv4:       true,
			expectedMountOpts: []string{"vers=4.1"},
		},
		// Non-VolumePool volumes are unchanged.
		{
			name:              "Instance volume, protocol omitted: no defaults",
			volumeID:          testVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1"},
			expectedMountOpts: []string{},
		},
		{
			name:              "Instance volume, explicit NFS_V3: no defaults",
			volumeID:          testVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			expectedMountOpts: []string{},
		},
		{
			name:              "Instance volume, explicit NFS_V3, NFSv4 feature enabled: no defaults",
			volumeID:          testVolumeID,
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			enableNFSv4:       true,
			expectedMountOpts: []string{},
		},
		{
			name:              "Instance volume respects MountFlags",
			volumeID:          testVolumeID,
			mountFlags:        []string{"nolock"},
			volumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			expectedMountOpts: []string{"nolock"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: tc.enableNFSv4}

			stagingTargetPath := filepath.Join(t.TempDir(), "staging")
			stageReq := &csi.NodeStageVolumeRequest{
				VolumeId:          tc.volumeID,
				StagingTargetPath: stagingTargetPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: tc.mountFlags,
						},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				VolumeContext: tc.volumeContext,
			}

			if _, err := testEnv.ns.NodeStageVolume(context.Background(), stageReq); err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}

			validateMountPoint(t, tc.name, testEnv.fm, &mount.MountPoint{
				Device: expectedDevice,
				Path:   stagingTargetPath,
				Type:   "nfs",
				Opts:   tc.expectedMountOpts,
			})

			// NodeUnstageVolume does not depend on mount options; verify the staged
			// mount is still cleaned up normally.
			unstageReq := &csi.NodeUnstageVolumeRequest{
				VolumeId:          tc.volumeID,
				StagingTargetPath: stagingTargetPath,
			}
			if _, err := testEnv.ns.NodeUnstageVolume(context.Background(), unstageReq); err != nil {
				t.Fatalf("NodeUnstageVolume failed: %v", err)
			}
			validateMountPoint(t, tc.name+" (after unstage)", testEnv.fm, nil)
		})
	}
}

func TestNodeStageVolume_VolumePoolAlreadyMounted(t *testing.T) {
	testEnv := initTestNodeServer(t)
	ns := testEnv.ns.(*nodeServer)
	ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}

	stagingTargetPath := filepath.Join(t.TempDir(), "staging")
	if err := os.MkdirAll(stagingTargetPath, 0750); err != nil {
		t.Fatalf("failed to create staging path: %v", err)
	}
	existing := mount.MountPoint{
		Device: "10.1.1.1:/vol1",
		Path:   stagingTargetPath,
		Type:   "nfs",
		Opts:   []string{"existing-opt"},
	}
	testEnv.fm.MountPoints = []mount.MountPoint{existing}

	stageReq := &csi.NodeStageVolumeRequest{
		VolumeId:          testVolumePoolVolumeID,
		StagingTargetPath: stagingTargetPath,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			},
		},
		VolumeContext: map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
	}

	if _, err := testEnv.ns.NodeStageVolume(context.Background(), stageReq); err != nil {
		t.Fatalf("NodeStageVolume failed: %v", err)
	}

	// The existing mount must be left untouched: no remount and no default options injected.
	validateMountPoint(t, "already mounted", testEnv.fm, &existing)
}

func TestNodeUnstageVolumeUpdateLockInfo(t *testing.T) {
	basePath, err := ioutil.TempDir("", "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	stagingTargetPath := filepath.Join(basePath, "staging")
	cases := []struct {
		name       string
		req        *csi.NodeUnstageVolumeRequest
		existingCM *corev1.ConfigMap
		expectedCM *corev1.ConfigMap
		expectErr  bool
	}{
		{
			name: "configmap for the current node exists, key exists in configmap",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-filestore.vol1.123456.127_0_0_1": "1.1.1.2",
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1":       "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-filestore.vol1.123456.127_0_0_1": "1.1.1.2",
				},
			},
		},
		{
			name: "configmap for the current node exists, key not exists in configmap",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-filestore.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-filestore.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
		},
		{
			name: "configmap exists, key exists, configmap empty after removing the key",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingTargetPath,
			},
			existingCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{
					"test-project.us-central1-c.test-csi.vol1.123456.127_0_0_1": "1.1.1.1",
				},
			},
			expectedCM: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "fscsi-test-node",
					Namespace:  util.ManagedFilestoreCSINamespace,
					Finalizers: []string{lockrelease.ConfigMapFinalzer},
				},
				Data: map[string]string{},
			},
		},
	}
	for _, test := range cases {
		client := fake.NewSimpleClientset(test.existingCM)
		server := initTestNodeServerWithKubeClient(t, client)
		ctx := context.Background()
		err := server.nodeUnstageVolumeUpdateLockInfo(ctx, test.req)
		if gotExpected := gotExpectedError(test.name, test.expectErr, err); gotExpected != nil {
			t.Fatal(gotExpected)
		}
		cm, err := client.CoreV1().ConfigMaps(test.existingCM.Namespace).Get(ctx, test.existingCM.Name, metav1.GetOptions{})
		if test.expectedCM == nil {
			if !apiError.IsNotFound(err) {
				t.Fatalf("test %q failed: unexpected error %v", test.name, err)
			}
			if cm != nil {
				t.Fatalf("test %q failed: expecting %v to be deleted", test.name, *cm)
			}
			return
		}
		if err != nil {
			t.Fatalf("test %q failed: unexpected error %v", test.name, err)
		}
		if test.expectedCM == nil {
			t.Fatalf("test %q failed: expecting %v to be deleted", test.name, *cm)
		}
		if diff := cmp.Diff(test.expectedCM, cm); diff != "" {
			t.Errorf("test %q failed: unexpected diff (-want +got):\n%s", test.name, diff)
		}
	}
}

func gotExpectedError(testFunc string, wantErr bool, err error) error {
	if err != nil && !wantErr {
		return fmt.Errorf("%s got error %v, want nil", testFunc, err)
	}
	if err == nil && wantErr {
		return fmt.Errorf("%s got nil, want error", testFunc)
	}
	return nil
}

// NodeStageVolume mounts a volume pool volume from the mount point in its
// publish context, which ControllerPublishVolume returns, if it has both the
// IP address and the share name: the volume may have moved to another share
// since CreateVolume returned the mount point in its volume context, or it may
// have had none then.
func TestNodeStageVolume_VolumePoolPublishContext(t *testing.T) {
	volumeContext := map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol}
	noMountPoint := map[string]string{attrFileProtocol: v3FileProtocol}
	newMountPoint := map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"}

	tests := []struct {
		name           string
		volumeID       string // a volume pool volume if empty
		volumeContext  map[string]string
		publishContext map[string]string
		wantDevice     string
		wantCode       codes.Code
		wantMsg        string // a part of the error message, if set
	}{
		{
			name:           "the publish context's mount point replaces the volume context's",
			volumeContext:  volumeContext,
			publishContext: newMountPoint,
			wantDevice:     "10.1.2.3:/share_1",
		},
		{
			name:           "the same mount point in both",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1"},
			wantDevice:     "10.1.1.1:/vol1",
		},
		{
			name:          "without a publish context, the volume context's mount point",
			volumeContext: volumeContext,
			wantDevice:    "10.1.1.1:/vol1",
		},
		{
			name:           "a publish context with empty values counts as none",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "", attrVolume: ""},
			wantDevice:     "10.1.1.1:/vol1",
		},
		{
			name:           "a volume created without a mount point",
			volumeContext:  noMountPoint,
			publishContext: newMountPoint,
			wantDevice:     "10.1.2.3:/share_1",
		},
		{
			// The two values never come from different contexts.
			name:           "a publish context without a share name",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3"},
			wantCode:       codes.InvalidArgument,
			wantMsg:        "must have both or neither",
		},
		{
			name:           "a publish context without an IP address",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrVolume: "share_1"},
			wantCode:       codes.InvalidArgument,
			wantMsg:        "must have both or neither",
		},
		{
			name:          "no mount point anywhere",
			volumeContext: noMountPoint,
			wantCode:      codes.InvalidArgument,
			wantMsg:       "must be published to this node first",
		},
		{
			name:          "an IP address without a share name in the volume context",
			volumeContext: map[string]string{attrIP: "10.1.1.1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
			wantMsg:       "must be published to this node first",
		},
		{
			name:          "a share name without an IP address in the volume context",
			volumeContext: map[string]string{attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
			wantMsg:       "must be published to this node first",
		},
		{
			name:           "invalid IP address in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "not-an-ip", attrVolume: "share_1"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:          "loopback IP in the volume context",
			volumeContext: map[string]string{attrIP: "127.0.0.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
		},
		{
			name:          "link-local metadata IP in the volume context",
			volumeContext: map[string]string{attrIP: "169.254.169.254", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
		},
		{
			name:          "IPv6 loopback in the volume context",
			volumeContext: map[string]string{attrIP: "::1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
		},
		{
			name:          "IPv4-mapped IPv6 in the volume context",
			volumeContext: map[string]string{attrIP: "::ffff:10.0.0.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			wantCode:      codes.InvalidArgument,
		},
		{
			name:           "share name equal to dot in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "."},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with slash in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "/share"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with path traversal in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "../share"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name starting with hyphen in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "-share"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with whitespace in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "share name"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with control character in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "share\n"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with backslash in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: `share\1`},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with colon in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "share:1"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with comma in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "share,1"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name starting with dot in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: ".hidden"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "share name with embedded dotdot in the publish context",
			volumeContext:  volumeContext,
			publishContext: map[string]string{attrIP: "10.1.2.3", attrVolume: "share..1"},
			wantCode:       codes.InvalidArgument,
		},
		{
			name:           "VolumePool ID containing modeMultishare dispatches as VolumePool",
			volumeID:       "volumepool://test-project/us-central1/my-pool/volumes/test-vol?x=modeMultishare",
			volumeContext:  volumeContext,
			publishContext: newMountPoint,
			wantDevice:     "10.1.2.3:/share_1",
		},
		{
			name:           "wrong-case VolumePool scheme is rejected with InvalidArgument",
			volumeID:       "VolumePool://test-project/us-central1/my-pool/volumes/test-vol?ip=10.1.1.1",
			volumeContext:  volumeContext,
			publishContext: newMountPoint,
			wantCode:       codes.InvalidArgument,
			wantMsg:        "scheme must be lowercase",
		},
		{
			name:           "other volumes ignore the publish context",
			volumeID:       testVolumeID,
			volumeContext:  volumeContext,
			publishContext: newMountPoint,
			wantDevice:     "10.1.1.1:/vol1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
			volumeID := tc.volumeID
			if volumeID == "" {
				volumeID = testVolumePoolVolumeID
			}
			req := &csi.NodeStageVolumeRequest{
				VolumeId:          volumeID,
				StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     maps.Clone(tc.volumeContext),
				PublishContext:    tc.publishContext,
			}

			_, err := testEnv.ns.NodeStageVolume(context.Background(), req)
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("NodeStageVolume() error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			if !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if diff := cmp.Diff(tc.volumeContext, req.GetVolumeContext()); diff != "" {
				t.Errorf("NodeStageVolume() changed the request's volume context (-before +after):\n%s", diff)
			}
			if tc.wantCode != codes.OK {
				if len(testEnv.fm.MountPoints) != 0 {
					t.Errorf("got mounts %+v, want none", testEnv.fm.MountPoints)
				}
				return
			}
			if len(testEnv.fm.MountPoints) != 1 {
				t.Fatalf("got mounts %+v, want one", testEnv.fm.MountPoints)
			}
			mnt := testEnv.fm.MountPoints[0]
			if mnt.Device != tc.wantDevice {
				t.Errorf("mounted %q, want %q", mnt.Device, tc.wantDevice)
			}
			// A volume pool volume still gets the NFSv3 default mount options.
			wantOpts := []string{}
			if isVolumePoolVolumeID(volumeID) {
				wantOpts = volumePoolNFSv3DefaultMountOptions()
			}
			if diff := cmp.Diff(wantOpts, mnt.Opts); diff != "" {
				t.Errorf("mount options mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// listMounter is a fake mounter whose mount table, as List reports it, is what
// list returns, while its mount points are the fake mounter's.
type listMounter struct {
	*mount.FakeMounter
	list func() ([]mount.MountPoint, error)
}

func (m listMounter) List() ([]mount.MountPoint, error) { return m.list() }

// TestNodeStageVolume_VolumePoolStagingSource checks NodeStageVolume of a volume
// pool volume whose staging path is mounted already. With a mount point from
// the publish context, it succeeds, without a new mount, only if every mount of
// the path, which it finds through symbolic links as the mount table lists the
// resolved path, is from that mount point, and otherwise it fails, never
// reporting a stale mount as staged: a volume moves to another share when it is
// unfrozen, so a staging path whose unstage failed can still be mounted from
// the share that the volume had. With the volume context's mount point, which
// never changes, the mounted path is staged without a look at the mount table,
// as before, for example when Kubernetes stages the volume again.
func TestNodeStageVolume_VolumePoolStagingSource(t *testing.T) {
	const mountPoint, oldShare = "10.1.2.3:/share_1", "10.1.1.1:/vol1"
	publishContext := map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"}
	failingList := func() ([]mount.MountPoint, error) { return nil, errors.New("failed to read /proc/mounts") }
	emptyList := func() ([]mount.MountPoint, error) { return nil, nil }
	for _, tc := range []struct {
		name string
		// volumeID is a volume pool volume if empty.
		volumeID string
		// symlink is whether the staging path goes through a symbolic link.
		symlink bool
		// mountedFrom are the sources that the staging path is mounted from,
		// in mount order.
		mountedFrom    []string
		publishContext map[string]string
		// list, if set, is the mount table that the mounter lists instead
		// of its mounts.
		list     func() ([]mount.MountPoint, error)
		wantCode codes.Code
		wantMsg  string // a part of the error message, if set
	}{
		{name: "mounted from the publish context's mount point", mountedFrom: []string{mountPoint}, publishContext: publishContext},
		{name: "mounted from the mount point with a trailing slash", mountedFrom: []string{mountPoint + "/"}, publishContext: publishContext},
		{
			name:           "mounted from the share that the volume had before its unfreeze",
			mountedFrom:    []string{oldShare},
			publishContext: publishContext,
			wantCode:       codes.AlreadyExists,
			wantMsg:        "staged at",
		},
		{
			name:           "mounted from another share with the same IP address",
			mountedFrom:    []string{"10.1.2.3:/share_0"},
			publishContext: publishContext,
			wantCode:       codes.AlreadyExists,
			wantMsg:        fmt.Sprintf("from %q, but its mount point is now %q", "10.1.2.3:/share_0", mountPoint),
		},
		{name: "a symbolic link in the staging path, mounted from the mount point", symlink: true, mountedFrom: []string{mountPoint}, publishContext: publishContext},
		{
			name:           "a symbolic link in the staging path, mounted from another share",
			symlink:        true,
			mountedFrom:    []string{oldShare},
			publishContext: publishContext,
			wantCode:       codes.AlreadyExists,
			wantMsg:        fmt.Sprintf("from %q, but its mount point is now %q", oldShare, mountPoint),
		},
		{name: "mounted twice from the mount point", mountedFrom: []string{mountPoint, mountPoint + "/"}, publishContext: publishContext},
		{
			name:           "mounted twice, the second time from another share",
			mountedFrom:    []string{mountPoint, oldShare},
			publishContext: publishContext,
			wantCode:       codes.AlreadyExists,
			wantMsg:        fmt.Sprintf("from %q, but its mount point is now %q", oldShare, mountPoint),
		},
		{
			name:           "mounted twice, the first time from another share",
			mountedFrom:    []string{oldShare, mountPoint},
			publishContext: publishContext,
			wantCode:       codes.AlreadyExists,
			wantMsg:        fmt.Sprintf("from %q, but its mount point is now %q", oldShare, mountPoint),
		},
		{name: "the mount table can't be read", mountedFrom: []string{mountPoint}, publishContext: publishContext, list: failingList, wantCode: codes.Internal},
		{name: "a mount point that the mount table doesn't list", mountedFrom: []string{mountPoint}, publishContext: publishContext, list: emptyList, wantCode: codes.Internal},
		// Without a publish context, the source is the volume context's,
		// which the staging path was mounted from: it isn't checked.
		{name: "without a publish context, mounted from the volume context's mount point", mountedFrom: []string{oldShare}},
		{name: "without a publish context, mounted from another share", mountedFrom: []string{mountPoint}},
		{name: "without a publish context, a mount table that can't be read", mountedFrom: []string{oldShare}, list: failingList},
		{
			// Other volumes are unchanged: a mounted staging path is staged.
			name:           "other volumes don't check the source",
			volumeID:       testVolumeID,
			mountedFrom:    []string{"10.9.9.9:/other"},
			publishContext: publishContext,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
			dir := t.TempDir()
			mountPath := filepath.Join(dir, "real", "staging")
			if err := os.MkdirAll(mountPath, 0750); err != nil {
				t.Fatalf("failed to create the staging path: %v", err)
			}
			stagingTargetPath := mountPath
			if tc.symlink {
				if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link")); err != nil {
					t.Fatalf("failed to create a symbolic link: %v", err)
				}
				stagingTargetPath = filepath.Join(dir, "link", "staging")
			}
			// The mount table lists the path with every symbolic link resolved.
			resolved, err := filepath.EvalSymlinks(mountPath)
			if err != nil {
				t.Fatalf("failed to resolve %s: %v", mountPath, err)
			}
			for _, source := range tc.mountedFrom {
				testEnv.fm.MountPoints = append(testEnv.fm.MountPoints, mount.MountPoint{Device: source, Path: resolved, Type: "nfs"})
			}
			before := append([]mount.MountPoint(nil), testEnv.fm.MountPoints...)
			if tc.list != nil {
				ns.mounter = listMounter{FakeMounter: testEnv.fm, list: tc.list}
			}
			volumeID := tc.volumeID
			if volumeID == "" {
				volumeID = testVolumePoolVolumeID
			}

			_, err = testEnv.ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
				VolumeId:          volumeID,
				StagingTargetPath: stagingTargetPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
				PublishContext:    tc.publishContext,
			})
			if code := status.Code(err); code != tc.wantCode {
				t.Fatalf("NodeStageVolume() error = %v (code %v), want code %v", err, code, tc.wantCode)
			}
			if msg := status.Convert(err).Message(); !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", msg, tc.wantMsg)
			}
			// The mounts are left as they are: no new mount, no unmount.
			if diff := cmp.Diff(before, testEnv.fm.MountPoints); diff != "" {
				t.Errorf("mounts changed (-before +after):\n%s", diff)
			}
		})
	}
}

// TestCheckVolumePoolStagingSource_ParentSymlinkAndTrailingSlashWithoutLeaf
// verifies that checkVolumePoolStagingSource resolves symlinks ONLY on the
// local parent directory and cleans trailing slashes, without calling
// lstat/EvalSymlinks on the mounted NFS leaf (avoiding a second stat or
// ESTALE/EACCES resolution failure on a stale NFS mount).
func TestCheckVolumePoolStagingSource_ParentSymlinkAndTrailingSlashWithoutLeaf(t *testing.T) {
	const currentSource, staleSource = "10.1.2.3:/share_1", "10.1.1.1:/vol1"
	dir := t.TempDir()
	realParent := filepath.Join(dir, "real")
	if err := os.MkdirAll(realParent, 0750); err != nil {
		t.Fatalf("mkdir real parent: %v", err)
	}
	linkParent := filepath.Join(dir, "link")
	if err := os.Symlink(realParent, linkParent); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	resolvedParent, err := filepath.EvalSymlinks(realParent)
	if err != nil {
		t.Fatalf("EvalSymlinks(realParent): %v", err)
	}
	// Intentionally do NOT create the "staging" leaf directory on disk so that
	// filepath.EvalSymlinks on the full leaf path would fail (as on ESTALE).
	resolvedMountPath := filepath.Join(resolvedParent, "staging")
	stagingPathWithTrailingSlash := filepath.Join(linkParent, "staging") + "/"

	for _, tc := range []struct {
		name          string
		mounted       string
		mountPathSuff string
		wantCode      codes.Code
	}{
		{name: "matching mount source returns OK", mounted: currentSource, wantCode: codes.OK},
		{name: "stale mount source returns AlreadyExists", mounted: staleSource, wantCode: codes.AlreadyExists},
		{name: "deleted suffix (escaped) stale mount returns AlreadyExists", mounted: staleSource, mountPathSuff: `\040(deleted)`, wantCode: codes.AlreadyExists},
		{name: "deleted suffix (unescaped) stale mount returns AlreadyExists", mounted: staleSource, mountPathSuff: " (deleted)", wantCode: codes.AlreadyExists},
		{name: "deleted suffix (escaped) matching source returns OK", mounted: currentSource, mountPathSuff: `\040(deleted)`, wantCode: codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			testEnv.fm.MountPoints = []mount.MountPoint{{Device: tc.mounted, Path: resolvedMountPath + tc.mountPathSuff, Type: "nfs"}}

			err := ns.checkVolumePoolStagingSource(testVolumePoolVolumeID, stagingPathWithTrailingSlash, currentSource, nil)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("checkVolumePoolStagingSource() error = %v (code %v), want code %v", err, got, tc.wantCode)
			}
		})
	}
}

// corruptedMounter simulates IsLikelyNotMountPoint returning a corrupted-mount
// error (such as ESTALE or EACCES on a stale NFS mount) while still returning
// the mount table from List().
type corruptedMounter struct {
	*mount.FakeMounter
	statErr error
	list    func() ([]mount.MountPoint, error)
}

func (m corruptedMounter) IsLikelyNotMountPoint(string) (bool, error) {
	return true, m.statErr
}

func (m corruptedMounter) List() ([]mount.MountPoint, error) {
	if m.list != nil {
		return m.list()
	}
	return m.FakeMounter.List()
}

// TestNodeStageVolume_VolumePoolCorruptedStagingMount verifies that when
// IsLikelyNotMountPoint fails with a corrupted-mount error (e.g. syscall.ESTALE)
// during a Volume Pool publish-context stage, NodeStageVolume inspects the
// mount table: a stale share mismatch returns AlreadyExists (telling the CO to
// unstage first), while a corrupted mount from the same share fails closed with
// Internal rather than returning OK.
func TestNodeStageVolume_VolumePoolCorruptedStagingMount(t *testing.T) {
	const currentSource, staleSource = "10.1.2.3:/share_1", "10.1.1.1:/vol1"
	publishContext := map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"}

	for _, tc := range []struct {
		name          string
		statErr       error
		mountedFrom   string
		mountPathSuff string
		listErr       error
		wantCode      codes.Code
		wantMsg       string
	}{
		{
			name:        "ESTALE with mismatched share returns AlreadyExists",
			statErr:     syscall.ESTALE,
			mountedFrom: staleSource,
			wantCode:    codes.AlreadyExists,
			wantMsg:     fmt.Sprintf("from %q, but its mount point is now %q", staleSource, currentSource),
		},
		{
			name:          "PathError ESTALE with deleted suffix and mismatched share returns AlreadyExists",
			statErr:       &os.PathError{Op: "stat", Path: "/staging", Err: syscall.ESTALE},
			mountedFrom:   staleSource,
			mountPathSuff: `\040(deleted)`,
			wantCode:      codes.AlreadyExists,
			wantMsg:       fmt.Sprintf("from %q, but its mount point is now %q", staleSource, currentSource),
		},
		{
			name:        "ESTALE with matching share fails closed with Internal",
			statErr:     syscall.ESTALE,
			mountedFrom: currentSource,
			wantCode:    codes.Internal,
			wantMsg:     "corrupted",
		},
		{
			name:     "ESTALE with unreadable mount table returns Internal",
			statErr:  syscall.ESTALE,
			listErr:  errors.New("failed to read /proc/mounts"),
			wantCode: codes.Internal,
			wantMsg:  "failed to read the mount table",
		},
		{
			name:     "ESTALE with missing mount table entry wraps ESTALE as Internal",
			statErr:  syscall.ESTALE,
			wantCode: codes.Internal,
			wantMsg:  syscall.ESTALE.Error(),
		},
		{
			name:     "EACCES on unmounted parent dir wraps EACCES as Internal without claiming mount point",
			statErr:  syscall.EACCES,
			wantCode: codes.Internal,
			wantMsg:  syscall.EACCES.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks(TempDir): %v", err)
			}
			stagingPath := filepath.Join(dir, "staging")
			if tc.mountedFrom != "" {
				testEnv.fm.MountPoints = []mount.MountPoint{{
					Device: tc.mountedFrom,
					Path:   stagingPath + tc.mountPathSuff,
					Type:   "nfs",
				}}
			}
			cm := corruptedMounter{FakeMounter: testEnv.fm, statErr: tc.statErr}
			if tc.listErr != nil {
				cm.list = func() ([]mount.MountPoint, error) { return nil, tc.listErr }
			}
			ns.mounter = cm

			_, err = ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumePoolVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
				PublishContext:    publishContext,
			})
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("NodeStageVolume() error = %v (code %v), want code %v", err, got, tc.wantCode)
			}
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Errorf("error message %q does not contain %q", status.Convert(err).Message(), tc.wantMsg)
			}
			if tc.mountedFrom == "" && tc.listErr == nil && strings.Contains(status.Convert(err).Message(), "is a mount point") {
				t.Errorf("unmounted corrupted error %q must not falsely claim path is a mount point", status.Convert(err).Message())
			}
		})
	}
}

// TestCheckVolumePoolStagingSource_ProcMountsOctalEscapes verifies that Linux
// /proc/mounts octal escapes (\040, \011, \012, \134) in mount paths and
// devices are unescaped in a single pass before comparing against the staging
// path and expected NFS source.
func TestCheckVolumePoolStagingSource_ProcMountsOctalEscapes(t *testing.T) {
	const currentSource, staleSource = "10.1.2.3:/share_1", "10.1.1.1:/vol1"
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	spaceParent := filepath.Join(dir, "with space")
	if err := os.MkdirAll(spaceParent, 0750); err != nil {
		t.Fatalf("mkdir spaceParent: %v", err)
	}
	stagingPath := filepath.Join(spaceParent, "staging")
	escapedPath := strings.ReplaceAll(stagingPath, " ", `\040`)

	for _, tc := range []struct {
		name     string
		path     string
		device   string
		wantCode codes.Code
	}{
		{name: "escaped space path matching source returns OK", path: escapedPath, device: currentSource, wantCode: codes.OK},
		{name: "escaped space path with deleted suffix matching source returns OK", path: escapedPath + `\040(deleted)`, device: currentSource, wantCode: codes.OK},
		{name: "escaped space path with stale source returns AlreadyExists", path: escapedPath, device: staleSource, wantCode: codes.AlreadyExists},
		{name: "escaped device with space mismatches returns AlreadyExists", path: escapedPath, device: `10.1.2.3:/share\0401`, wantCode: codes.AlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			ns := testEnv.ns.(*nodeServer)
			testEnv.fm.MountPoints = []mount.MountPoint{{Device: tc.device, Path: tc.path, Type: "nfs"}}

			err := ns.checkVolumePoolStagingSource(testVolumePoolVolumeID, stagingPath, currentSource, nil)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("checkVolumePoolStagingSource() error = %v (code %v), want code %v", err, got, tc.wantCode)
			}
		})
	}

	// Single-pass unescaping must not turn \134040 (literal "\040") into space.
	if got := procMountsUnescaper.Replace(`/tmp/a\134040b\040c\011d\012e`); got != "/tmp/a\\040b c\td\ne" {
		t.Errorf("procMountsUnescaper produced %q, want %q", got, "/tmp/a\\040b c\td\ne")
	}
}

// TestNodeStageVolume_OSErrorsWrappedAsInternal checks that OS errors from
// isDirMounted (non-NotExist, non-corrupted) and os.MkdirAll are returned as
// gRPC codes.Internal rather than unwrapped codes.Unknown.
func TestNodeStageVolume_OSErrorsWrappedAsInternal(t *testing.T) {
	t.Run("isDirMounted non-corrupted error returns Internal", func(t *testing.T) {
		testEnv := initTestNodeServer(t)
		ns := testEnv.ns.(*nodeServer)
		ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
		ns.mounter = corruptedMounter{FakeMounter: testEnv.fm, statErr: syscall.ENOTDIR}

		_, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          testVolumePoolVolumeID,
			StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			PublishContext:    map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"},
		})
		if got := status.Code(err); got != codes.Internal {
			t.Fatalf("NodeStageVolume() error = %v (code %v), want code %v", err, got, codes.Internal)
		}
	})

	t.Run("MkdirAll error returns Internal", func(t *testing.T) {
		testEnv := initTestNodeServer(t)
		ns := testEnv.ns.(*nodeServer)
		ns.features.FeatureNFSv4Support = &FeatureNFSv4Support{Enabled: false}
		// Place a regular file where the parent directory would be created so
		// os.IsNotExist is true on stat (via ENOTDIR/NotExist) or trigger MkdirAll
		// failure directly by returning os.ErrNotExist from IsLikelyNotMountPoint
		// while the target path itself is a regular file.
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
			t.Fatalf("write blocker file: %v", err)
		}
		ns.mounter = corruptedMounter{FakeMounter: testEnv.fm, statErr: os.ErrNotExist}

		_, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          testVolumePoolVolumeID,
			StagingTargetPath: filepath.Join(blocker, "staging"),
			VolumeCapability:  testVolumeCapability,
			VolumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
			PublishContext:    map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"},
		})
		if got := status.Code(err); got != codes.Internal {
			t.Fatalf("NodeStageVolume() error = %v (code %v), want code %v", err, got, codes.Internal)
		}
		if !strings.Contains(status.Convert(err).Message(), "mkdir failed") {
			t.Errorf("error message = %q, want mkdir failed", status.Convert(err).Message())
		}
	})
}

// TestNodeUnstageVolume_VolumePoolWithLockRelease verifies that
// NodeUnstageVolume (and NodeStageVolume even if supportLockRelease is set on a
// static VolumePool PV) skips lock-release ConfigMap updates for Volume Pool
// volumes when --feature-lock-release=true and an fscsi-<node> ConfigMap
// already exists on the node.
func TestNodeUnstageVolume_VolumePoolWithLockRelease(t *testing.T) {
	existingCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:       lockrelease.ConfigMapNamePrefix + "test-node",
			Namespace:  util.ManagedFilestoreCSINamespace,
			Finalizers: []string{lockrelease.ConfigMapFinalzer},
		},
		Data: map[string]string{
			"test-project.us-central1-c.enterprise-inst.vol1.123456.10_0_0_1": "10.1.1.1",
		},
	}

	t.Run("NodeUnstageVolume skips lock info update when fscsi ConfigMap exists", func(t *testing.T) {
		client := fake.NewSimpleClientset(existingCM.DeepCopy())
		ns := initTestNodeServerWithKubeClient(t, client)
		stagingPath := filepath.Join(t.TempDir(), "staging")
		if err := os.MkdirAll(stagingPath, 0750); err != nil {
			t.Fatalf("mkdir stagingPath: %v", err)
		}
		ns.mounter = &mount.FakeMounter{MountPoints: []mount.MountPoint{{Device: "10.1.2.3:/share_1", Path: stagingPath, Type: "nfs"}}}

		if _, err := ns.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId:          testVolumePoolVolumeID,
			StagingTargetPath: stagingPath,
		}); err != nil {
			t.Fatalf("NodeUnstageVolume() error = %v, want nil", err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Errorf("NodeUnstageVolume() made Kubernetes API calls %v, want none", actions)
		}
		cm, err := client.CoreV1().ConfigMaps(existingCM.Namespace).Get(context.Background(), existingCM.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get ConfigMap: %v", err)
		}
		if diff := cmp.Diff(existingCM.Data, cm.Data); diff != "" {
			t.Errorf("fscsi ConfigMap data modified (-want +got):\n%s", diff)
		}
	})

	t.Run("NodeStageVolume skips lock info update even if static PV sets supportLockRelease", func(t *testing.T) {
		client := fake.NewSimpleClientset(existingCM.DeepCopy())
		ns := initTestNodeServerWithKubeClient(t, client)
		stagingPath := filepath.Join(t.TempDir(), "staging")

		if _, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId:          testVolumePoolVolumeID,
			StagingTargetPath: stagingPath,
			VolumeCapability:  testVolumeCapability,
			VolumeContext: map[string]string{
				attrIP:                 "10.1.1.1",
				attrVolume:             "vol1",
				attrFileProtocol:       v3FileProtocol,
				attrSupportLockRelease: "true",
			},
		}); err != nil {
			t.Fatalf("NodeStageVolume() error = %v, want nil", err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Errorf("NodeStageVolume() made Kubernetes API calls %v, want none", actions)
		}
	})
}

// TestNodeStageVolume_VolumePoolLockReleaseIgnoresPublishContext is a
// regression test: with lock release on, NodeStageVolume of a volume pool
// volume over NFSv3, from a publish context that differs from its volume
// context, writes no lock info ConfigMap, because a volume pool volume has no
// supportLockRelease attribute.
func TestNodeStageVolume_VolumePoolLockReleaseIgnoresPublishContext(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := initTestNodeServerWithKubeClient(t, client)
	_, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId:          testVolumePoolVolumeID,
		StagingTargetPath: filepath.Join(t.TempDir(), "staging"),
		VolumeCapability:  testVolumeCapability,
		VolumeContext:     map[string]string{attrIP: "10.1.1.1", attrVolume: "vol1", attrFileProtocol: v3FileProtocol},
		PublishContext:    map[string]string{attrIP: "10.1.2.3", attrVolume: "share_1"},
	})
	if err != nil {
		t.Fatalf("NodeStageVolume() error = %v", err)
	}
	if actions := client.Actions(); len(actions) != 0 {
		t.Errorf("NodeStageVolume() made Kubernetes API calls %v, want none", actions)
	}
}
