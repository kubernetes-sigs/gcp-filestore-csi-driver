/*
Copyright 2023 The Kubernetes Authors.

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
	"fmt"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	storageListers "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/strings/slices"
	v1 "sigs.k8s.io/gcp-filestore-csi-driver/pkg/apis/multishare/v1"
	cloud "sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/util"
)

func TestManagedInstanceAndShare(t *testing.T) {
	testClusterName := "testCluster"
	usCentral1c := "us-central1-c"
	usEast1c := "us-east1-c"
	usCentral1 := "us-central1"
	usEast1 := "us-East1"
	instance1 := "instance-1"
	share1 := "share-1"
	share2 := "share-2"
	testProject := "testProject"

	cases := []struct {
		name                         string
		clusterName                  string
		cloudZone                    string
		isRegional                   bool
		instances                    []*file.MultishareInstance
		shares                       []*file.Share
		expectedInstanceNames        []string
		expectedShareNames           []string
		expectedinstanceShareMapping map[string][]string
	}{
		{
			name:                         "empty results",
			clusterName:                  testClusterName,
			cloudZone:                    usCentral1c,
			isRegional:                   true,
			instances:                    []*file.MultishareInstance{},
			shares:                       []*file.Share{},
			expectedInstanceNames:        []string{},
			expectedShareNames:           []string{},
			expectedinstanceShareMapping: map[string][]string{},
		},
		{
			name:        "matching instance and shares",
			clusterName: testClusterName,
			cloudZone:   usCentral1c,
			isRegional:  true,
			instances: []*file.MultishareInstance{
				{
					Name:     instance1,
					Project:  testProject,
					Location: usCentral1,
					Labels: map[string]string{
						TagKeyClusterLocation:                  usCentral1,
						TagKeyClusterName:                      testClusterName,
						util.ParamMultishareInstanceScLabelKey: "enterprise-rwx",
					},
				},
			},
			shares: []*file.Share{
				{
					Name: share1,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usCentral1,
					},
				},
				{
					Name: share2,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usCentral1,
					},
				},
			},
			expectedInstanceNames: []string{instance1},
			expectedShareNames:    []string{share1, share2},
			expectedinstanceShareMapping: map[string][]string{
				instanceURI(testProject, usCentral1, instance1): {share1, share2},
			},
		},
		{
			name:        "instance tag not matching",
			clusterName: testClusterName,
			cloudZone:   usEast1c,
			isRegional:  false,
			instances: []*file.MultishareInstance{
				{
					Name:     instance1,
					Project:  testProject,
					Location: usCentral1,
					Labels: map[string]string{
						TagKeyClusterLocation:                  usCentral1,
						TagKeyClusterName:                      testClusterName,
						util.ParamMultishareInstanceScLabelKey: "enterprise-rwx",
					},
				},
			},
			shares: []*file.Share{
				{
					Name: share1,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usCentral1,
					},
				},
				{
					Name: share2,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usCentral1,
					},
				},
			},
			expectedInstanceNames: []string{},
			expectedShareNames:    []string{},
			expectedinstanceShareMapping: map[string][]string{
				instanceURI(testProject, usCentral1, instance1): {},
			},
		},
		{
			name:        "share parent not matching instance",
			clusterName: testClusterName,
			cloudZone:   usCentral1c,
			isRegional:  true,
			instances: []*file.MultishareInstance{
				{
					Name:     instance1,
					Project:  testProject,
					Location: usCentral1,
					Labels: map[string]string{
						TagKeyClusterLocation:                  usCentral1,
						TagKeyClusterName:                      testClusterName,
						util.ParamMultishareInstanceScLabelKey: "enterprise-rwx",
					},
				},
			},
			shares: []*file.Share{
				{
					Name: share1,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usEast1,
					},
				},
				{
					Name: share2,
					Parent: &file.MultishareInstance{
						Project:  testProject,
						Name:     instance1,
						Location: usCentral1,
					},
				},
			},
			expectedInstanceNames: []string{instance1},
			expectedShareNames:    []string{share2},
			expectedinstanceShareMapping: map[string][]string{
				instanceURI(testProject, usCentral1, instance1): {share2},
			},
		},
	}

	for _, test := range cases {
		recon := &MultishareReconciler{
			config: &GCFSDriverConfig{
				ClusterName: test.clusterName,
				IsRegional:  test.isRegional,
			},
			cloud: &cloud.Cloud{
				Zone: test.cloudZone,
			},
		}
		instances, shares, shareMap, _ := recon.managedInstanceAndShare(test.instances, test.shares)
		if len(instances) != len(test.expectedInstanceNames) {
			t.Errorf("want %d instances, got %d", len(test.expectedInstanceNames), len(instances))
		}
		if len(shares) != len(test.expectedShareNames) {
			t.Errorf("want %d shares, got %d", len(test.expectedShareNames), len(shares))
		}
		for _, instance := range instances {
			if !slices.Contains(test.expectedInstanceNames, instance.Name) {
				t.Errorf("want instance with names %v but got %q", test.expectedInstanceNames, instance.Name)
			}
		}
		for _, share := range shares {
			if !slices.Contains(test.expectedShareNames, share.Name) {
				t.Errorf("want instances with names %v but got %q", test.expectedShareNames, share.Name)
			}
		}
		for instanceURI, shareList := range shareMap {
			for _, share := range shareList {
				if !slices.Contains(test.expectedinstanceShareMapping[instanceURI], share.Name) {
					t.Errorf("instance %q should map to %v but got %q", instanceURI, test.expectedinstanceShareMapping[instanceURI], share.Name)
				}
			}
		}
	}
}

func TestInstanceEmpty(t *testing.T) {
	cases := []struct {
		name     string
		instance *v1.InstanceInfo
		expected bool
	}{
		{
			name: "empty instance",
			instance: &v1.InstanceInfo{
				Status: &v1.InstanceInfoStatus{
					ShareNames: []string{},
				},
			},
			expected: true,
		},
		{
			name: "non-empty instance",
			instance: &v1.InstanceInfo{
				Status: &v1.InstanceInfoStatus{
					ShareNames: []string{"share1"},
				},
			},
			expected: false,
		},
		{
			name:     "nil status instance",
			instance: &v1.InstanceInfo{},
			expected: false,
		},
	}

	for _, test := range cases {
		empty := instanceEmpty(test.instance)
		if empty != test.expected {
			t.Errorf("case %s result %v, want %v", test.name, empty, test.expected)
		}
	}
}

func instanceURI(project, location, name string) string {
	return fmt.Sprintf("projects/%s/locations/%s/instances/%s", project, location, name)
}

func TestReconcilerGenerateNewMultishareInstance(t *testing.T) {
	const storageClassName = "test-sc"

	cases := []struct {
		name               string
		params             map[string]string
		connectMode        string
		pscEndpointProject string
		addressMode        string
		expectErr          bool
	}{
		{
			name: "private service connect",
			params: map[string]string{
				ParamConnectMode: privateServiceConnect,
			},
			connectMode: privateServiceConnect,
			expectErr:   false,
		},
		{
			name: "private service connect with psc-endpoint-project",
			params: map[string]string{
				ParamConnectMode:        privateServiceConnect,
				ParamPscEndpointProject: "service-project",
			},
			connectMode:        privateServiceConnect,
			pscEndpointProject: "service-project",
			expectErr:          false,
		},
		{
			name: "private service connect with MODE_IPV6 and psc-endpoint-project",
			params: map[string]string{
				ParamConnectMode:        privateServiceConnect,
				ParamPscEndpointProject: "service-project",
				ParamAddressMode:        file.AddressModeIPv6,
			},
			connectMode:        privateServiceConnect,
			pscEndpointProject: "service-project",
			addressMode:        file.AddressModeIPv6,
			expectErr:          false,
		},
		{
			name: "direct peering with MODE_IPV4",
			params: map[string]string{
				ParamConnectMode: directPeering,
				ParamAddressMode: file.AddressModeIPv4,
			},
			connectMode: directPeering,
			addressMode: file.AddressModeIPv4,
			expectErr:   false,
		},
		{
			name: "psc-endpoint-project without private service connect",
			params: map[string]string{
				ParamConnectMode:        privateServiceAccess,
				ParamPscEndpointProject: "service-project",
			},
			expectErr: true,
		},
		{
			name: "MODE_IPV6 without private service connect",
			params: map[string]string{
				ParamConnectMode: privateServiceAccess,
				ParamAddressMode: file.AddressModeIPv6,
			},
			expectErr: true,
		},
		{
			name: "invalid address-mode",
			params: map[string]string{
				ParamConnectMode: privateServiceConnect,
				ParamAddressMode: "INVALID_MODE",
			},
			expectErr: true,
		},
		{
			name: "private service connect with reserved IP range",
			params: map[string]string{
				ParamConnectMode:     privateServiceConnect,
				ParamReservedIPRange: "test-range",
			},
			expectErr: true,
		},
		{
			name: "private service connect with reserved IPv4 CIDR",
			params: map[string]string{
				ParamConnectMode:      privateServiceConnect,
				ParamReservedIPV4CIDR: "10.0.0.0/22",
			},
			expectErr: true,
		},
	}

	recon := &MultishareReconciler{
		config: &GCFSDriverConfig{
			ClusterName: "test-cluster",
			IsRegional:  true,
		},
		cloud: &cloud.Cloud{Zone: "us-central1-c"},
		controllerServer: &controllerServer{config: &controllerServerConfig{
			multiShareController: &MultishareController{},
		}},
	}
	instanceInfo := &v1.InstanceInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name: util.InstanceURIToInstanceInfoName(
				instanceURI("test-project", "us-central1", "test-instance"),
			),
		},
		Spec: v1.InstanceInfoSpec{
			CapacityBytes:    util.MinMultishareInstanceSizeBytes,
			StorageClassName: storageClassName,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := indexer.Add(&storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: storageClassName},
				Parameters: test.params,
			}); err != nil {
				t.Fatalf("failed to add StorageClass: %v", err)
			}
			recon.scLister = storageListers.NewStorageClassLister(indexer)

			instance, err := recon.generateNewMultishareInstance(instanceInfo)
			if (err != nil) != test.expectErr {
				t.Errorf("got error %v, expectErr %v", err, test.expectErr)
				return
			}
			if err == nil {
				if instance.Network.ConnectMode != test.connectMode {
					t.Errorf("got connect mode %q, want %q", instance.Network.ConnectMode, test.connectMode)
				}
				if instance.Network.PscEndpointProject != test.pscEndpointProject {
					t.Errorf("got psc endpoint project %q, want %q", instance.Network.PscEndpointProject, test.pscEndpointProject)
				}
				if instance.Network.AddressMode != test.addressMode {
					t.Errorf("got address mode %q, want %q", instance.Network.AddressMode, test.addressMode)
				}
			}
		})
	}
}
