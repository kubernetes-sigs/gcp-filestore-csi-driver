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

package tests

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	. "github.com/onsi/ginkgo"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/compute"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
	testutils "sigs.k8s.io/gcp-filestore-csi-driver/test/e2e/utils"
	remote "sigs.k8s.io/gcp-filestore-csi-driver/test/remote"
)

func isRetryableCSIError(err error) bool {
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Unavailable, codes.Aborted:
		return true
	default:
		return false
	}
}

var _ = Describe("Google Cloud Filestore CSI Driver PSC", func() {
	for _, tc := range []struct {
		mode    string
		enabled *bool
	}{
		{mode: "manual", enabled: enablePSCManualE2E},
		{mode: "auto", enabled: enablePSCAutoE2E},
	} {
		tc := tc
		It(fmt.Sprintf("Should create -> mount/write/read -> delete in PSC %s mode", tc.mode), func() {
			if !*tc.enabled {
				Skip(fmt.Sprintf("PSC %s E2E test disabled", tc.mode))
			}

			baseCtx := getRandomTestContext()
			proj, zone, _ := baseCtx.Instance.GetIdentity()
			region, err := util.GetRegionFromZone(zone)
			Expect(err).To(BeNil())

			extraArgs := []string{"--psc-endpoint-creation-mode=" + tc.mode, "--feature-nfs-v4=true"}
			if tc.mode == "manual" {
				extraArgs = append(extraArgs, "--psc-endpoint-subnetwork="+*pscManualSubnetwork)
			}
			if *filestoreServiceEndpoint != "" {
				extraArgs = append(extraArgs, "--primary-filestore-service-endpoint="+*filestoreServiceEndpoint)
			}
			if *computeServiceEndpoint != "" {
				extraArgs = append(extraArgs, "--compute-service-endpoint="+*computeServiceEndpoint)
			}

			pscTC, err := testutils.GCFSClientAndDriverSetup(baseCtx.Instance, extraArgs...)
			Expect(err).To(BeNil())
			defer func() { Expect(remote.TeardownDriverAndClient(pscTC)).To(Succeed()) }()

			volName := testNamePrefix + string(uuid.NewUUID())
			params := map[string]string{
				"tier":         "regional",
				"connect-mode": "PRIVATE_SERVICE_CONNECT",
				"protocol":     "NFS_V4_1",
			}

			instURI := fmt.Sprintf(instanceURIFormat, proj, region, volName)
			pscName := compute.PSCEndpointResourceName(proj, region, volName)
			var vol *csi.Volume
			defer func() {
				volID := fmt.Sprintf("modeInstance/%s/%s/vol1", region, volName)
				if vol != nil {
					volID = vol.GetVolumeId()
				}
				var delErr error
				err := wait.PollImmediate(15*time.Second, 15*time.Minute, func() (bool, error) {
					delErr = pscTC.Client.DeleteVolume(volID)
					if delErr == nil {
						return true, nil
					}
					if isRetryableCSIError(delErr) {
						klog.Infof("DeleteVolume retrying for %s: %v", volID, delErr)
						return false, nil
					}
					return false, delErr
				})
				Expect(err).To(BeNil(), "DeleteVolume failed: %v (last err: %v)", err, delErr)
				_, err = fileInstancesService.Get(instURI).Do()
				Expect(file.IsHTTPNotFoundErr(err)).To(BeTrue(), "Filestore instance still exists after DeleteVolume: %v", err)
				if tc.mode == "manual" {
					_, err = computeService.ForwardingRules.Get(proj, region, pscName).Do()
					Expect(compute.IsNotFoundErr(err)).To(BeTrue(), "Forwarding rule still exists after DeleteVolume: %v", err)
					_, err = computeService.Addresses.Get(proj, region, pscName).Do()
					Expect(compute.IsNotFoundErr(err)).To(BeTrue(), "Address still exists after DeleteVolume: %v", err)
				}
			}()

			var createErr error
			err = wait.PollImmediate(15*time.Second, 20*time.Minute, func() (bool, error) {
				vol, createErr = pscTC.Client.CreateVolume(volName, zone, "", params)
				if createErr == nil {
					return true, nil
				}
				if isRetryableCSIError(createErr) {
					klog.Infof("CreateVolume retrying for %s: %v", volName, createErr)
					return false, nil
				}
				return false, createErr
			})
			Expect(err).To(BeNil(), "CreateVolume failed: %v (last err: %v)", err, createErr)

			inst, err := fileInstancesService.Get(instURI).Do()
			Expect(err).To(BeNil())
			Expect(inst.State).To(Equal(readyState))
			Expect(inst.Protocol).To(Equal("NFS_V4_1"))
			if tc.mode == "manual" {
				addr, err := computeService.Addresses.Get(proj, region, pscName).Do()
				Expect(err).To(BeNil())
				Expect(vol.GetVolumeContext()["ip"]).To(Equal(addr.Address))
				fr, err := computeService.ForwardingRules.Get(proj, region, pscName).Do()
				Expect(err).To(BeNil())
				Expect(fr.PscConnectionStatus).To(Equal(compute.ForwardingRuleStatusAccepted))
				Expect(fr.IPAddress).To(Equal(addr.Address))
			} else {
				Expect(vol.GetVolumeContext()["ip"]).ToNot(BeEmpty())
			}

			di := &DiskInfo{TestCtx: pscTC, Name: volName, Zone: region, Volume: vol}
			stageDir := filepath.Join("/tmp/", volName, "stage")
			publishDir := filepath.Join("/tmp/", volName, "mount")
			for _, dir := range []string{stageDir, publishDir} {
				Expect(testutils.MkdirAll(pscTC.Instance, dir)).To(Succeed())
			}
			defer func() { Expect(testutils.RmAll(pscTC.Instance, filepath.Join("/tmp/", volName))).To(Succeed()) }()

			cleanupMount := stageAndPublish(stageDir, publishDir, di)
			defer cleanupMount()
			validateWrite(publishDir, "testfile", "psc-e2e", pscTC.Instance)
			validateRead(publishDir, "testfile", "psc-e2e", pscTC.Instance)
		})
	}
})
