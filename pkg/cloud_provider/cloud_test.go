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

package cloud

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

func TestMaybeReadConfig_PSCFieldsAndComputeEndpoint(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "gce.conf")
	content := `[global]
project-id = svc-project
zone = us-central1-c
network-name = vpc-main
subnetwork-name = subnet-a
network-project-id = host-project
api-endpoint = https://compute.example.com/compute/v1/
`
	if err := os.WriteFile(cfgPath, []byte(content), 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	cfg, err := maybeReadConfig(cfgPath)
	if err != nil {
		t.Fatalf("maybeReadConfig failed: %v", err)
	}
	if cfg.Global.NetworkName != "vpc-main" || cfg.Global.SubnetworkName != "subnet-a" ||
		cfg.Global.NetworkProjectId != "host-project" || cfg.Global.ApiEndpoint != "https://compute.example.com/compute/v1/" {
		t.Fatalf("unexpected gce.conf global fields: %+v", cfg.Global)
	}
	if got := ResolveComputeEndpoint("https://compute.from-flag.goog/compute/v1/", cfg); got != "https://compute.from-flag.goog/compute/v1/" {
		t.Errorf("flag precedence failed: got %q", got)
	}
	if got := ResolveComputeEndpoint("", cfg); got != "https://compute.example.com/compute/v1/" {
		t.Errorf("gce.conf fallback failed: got %q", got)
	}
	if got := ResolveComputeEndpoint("", nil); got != "" {
		t.Errorf("default fallback failed: got %q", got)
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	ep := fs.String("compute-service-endpoint", "", "")
	_ = fs.Parse([]string{`--compute-service-endpoint=`})
	if ResolveComputeEndpoint(*ep, cfg) != "https://compute.example.com/compute/v1/" || ResolveComputeEndpoint("  ", nil) != "" {
		t.Errorf("empty/whitespace --compute-service-endpoint fallback failed")
	}
}

func TestResolveEndpointSubnetworkWithOverride(t *testing.T) {
	cases := []struct {
		name           string
		cloud          *Cloud
		region         string
		scSubnetwork   string
		wantSubnet     string
		wantErr        bool
		wantInvalidErr bool
	}{
		{
			name: "SC short name overrides flag and gce.conf",
			cloud: &Cloud{
				Project:               "svc-proj",
				PSCEndpointSubnetwork: "flag-subnet",
				Config:                &ConfigFile{Global: ConfigGlobal{SubnetworkName: "conf-subnet"}},
			},
			region: "us-central1", scSubnetwork: "sc-subnet",
			wantSubnet: "projects/svc-proj/regions/us-central1/subnetworks/sc-subnet",
		},
		{
			name: "SC short name resolves with network-project-id and domain-scoped project",
			cloud: &Cloud{
				Project: "example.com:svc-proj",
				Config:  &ConfigFile{Global: ConfigGlobal{SubnetworkName: "conf-subnet", NetworkProjectId: "example.com:host-proj"}},
			},
			region: "us-east-west1", scSubnetwork: "sc-subnet",
			wantSubnet: "projects/example.com:host-proj/regions/us-east-west1/subnetworks/sc-subnet",
		},
		{
			name:         "SC full resource path with domain-scoped project ID",
			cloud:        &Cloud{Project: "example.com:svc-proj"},
			region:       "us-east-west1",
			scSubnetwork: "projects/example.com:custom-proj/regions/us-east-west1/subnetworks/custom-sub",
			wantSubnet:   "projects/example.com:custom-proj/regions/us-east-west1/subnetworks/custom-sub",
		},
		{
			name:         "SC full https compute URL",
			cloud:        &Cloud{Project: "example.com:svc-proj"},
			region:       "us-east-west1",
			scSubnetwork: "https://compute.example.com/compute/v1/projects/example.com:custom-proj/regions/us-east-west1/subnetworks/custom-sub",
			wantSubnet:   "https://compute.example.com/compute/v1/projects/example.com:custom-proj/regions/us-east-west1/subnetworks/custom-sub",
		},
		{
			name: "fallback to flag when SC param empty",
			cloud: &Cloud{
				Project:               "svc-proj",
				PSCEndpointSubnetwork: "flag-subnet",
				Config:                &ConfigFile{Global: ConfigGlobal{SubnetworkName: "conf-subnet"}},
			},
			region:     "us-central1",
			wantSubnet: "projects/svc-proj/regions/us-central1/subnetworks/flag-subnet",
		},
		{
			name:   "fallback to gce.conf when SC and flag empty",
			cloud:  &Cloud{Project: "svc-proj", Config: &ConfigFile{Global: ConfigGlobal{SubnetworkName: "conf-subnet", NetworkProjectId: "host-proj"}}},
			region: "us-central1", wantSubnet: "projects/host-proj/regions/us-central1/subnetworks/conf-subnet",
		},
		{
			name:  "error when SC, flag, and gce.conf all empty",
			cloud: &Cloud{Project: "svc-proj", Config: &ConfigFile{}}, region: "us-central1", wantErr: true,
		},
		{
			name:  "region mismatch rejected",
			cloud: &Cloud{Project: "svc-proj"}, region: "us-central1",
			scSubnetwork: "projects/host-proj/regions/us-east1/subnetworks/custom-sub",
			wantErr:      true, wantInvalidErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.cloud.ResolveEndpointSubnetworkWithOverride(tc.region, tc.scSubnetwork)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantInvalidErr && !errors.Is(err, ErrInvalidSubnetwork) {
				t.Errorf("expected ErrInvalidSubnetwork, got %v", err)
			}
			if !tc.wantErr && got != tc.wantSubnet {
				t.Errorf("got %q, want %q", got, tc.wantSubnet)
			}
		})
	}

	c := &Cloud{Project: "svc-proj"}
	for _, bad := range []string{
		"projects/host-proj/global/networks/default",
		"projects/host-proj/regions/us-central1/subnetworks/custom-sub/",
		"https://www.googleapis.com/compute/v1/projects/host-proj/regions/us-central1/subnetworks/custom-sub?x=1",
		"https://www.googleapis.com/other/v1/projects/host-proj/regions/us-central1/subnetworks/custom-sub",
		"projects/a:b:c/regions/us-central1/subnetworks/custom-sub",
		"   ",
	} {
		if _, err := c.ResolveEndpointSubnetworkWithOverride("us-central1", bad); !errors.Is(err, ErrInvalidSubnetwork) {
			t.Errorf("ResolveEndpointSubnetworkWithOverride(%q): got %v, want ErrInvalidSubnetwork", bad, err)
		}
	}
}
