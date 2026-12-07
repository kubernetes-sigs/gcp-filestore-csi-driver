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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type countingTokenSource struct {
	calls atomic.Int32
	tok   *oauth2.Token
	err   error
}

func (c *countingTokenSource) Token() (*oauth2.Token, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return c.tok, nil
}

func TestNewLazyOAuthHTTPClient(t *testing.T) {
	if _, err := NewLazyOAuthHTTPClient(nil); err == nil {
		t.Fatal("NewLazyOAuthHTTPClient(nil) succeeded; want error")
	}

	ts := &countingTokenSource{
		tok: &oauth2.Token{
			AccessToken: "tenant-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		},
	}

	clientA, err := NewLazyOAuthHTTPClient(ts)
	if err != nil {
		t.Fatalf("NewLazyOAuthHTTPClient(ts) failed: %v", err)
	}
	if got := ts.calls.Load(); got != 0 {
		t.Fatalf("NewLazyOAuthHTTPClient eagerly called Token() %d times; want 0", got)
	}

	clientB, err := NewLazyOAuthHTTPClient(&countingTokenSource{err: errors.New("boom")})
	if err != nil {
		t.Fatalf("NewLazyOAuthHTTPClient(failing) failed: %v", err)
	}

	trA, ok := clientA.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("clientA.Transport type = %T; want *oauth2.Transport", clientA.Transport)
	}
	trB, ok := clientB.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("clientB.Transport type = %T; want *oauth2.Transport", clientB.Transport)
	}
	if trA.Base != trB.Base {
		t.Fatal("expected NewLazyOAuthHTTPClient instances to share one base transport")
	}

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	for i := 0; i < 2; i++ {
		resp, err := clientA.Get(srv.URL)
		if err != nil {
			t.Fatalf("clientA.Get attempt %d: %v", i, err)
		}
		resp.Body.Close()
	}
	if gotAuth != "Bearer tenant-token" {
		t.Fatalf("Authorization header = %q; want %q", gotAuth, "Bearer tenant-token")
	}
	if got := ts.calls.Load(); got != 1 {
		t.Fatalf("Token() called %d times across 2 requests; want 1 (reused)", got)
	}
}

func TestNewCloudWithTokenSource(t *testing.T) {
	if _, err := NewCloudWithTokenSource("v1", "", "us-central1-a", &countingTokenSource{}, "", ""); err == nil {
		t.Fatal("NewCloudWithTokenSource with empty project succeeded; want error")
	}
	if _, err := NewCloudWithTokenSource("v1", "tenant-proj", "us-central1-a", nil, "", ""); err == nil {
		t.Fatal("NewCloudWithTokenSource with nil tokenSource succeeded; want error")
	}

	failingTS := &countingTokenSource{err: errors.New("token server unreachable")}
	c, err := NewCloudWithTokenSource("v1", "tenant-proj", "us-central1-a", failingTS, "", "")
	if err != nil {
		t.Fatalf("NewCloudWithTokenSource failed: %v", err)
	}
	if got := failingTS.calls.Load(); got != 0 {
		t.Fatalf("NewCloudWithTokenSource called Token() %d times; want 0", got)
	}
	if c.Project != "tenant-proj" || c.Zone != "us-central1-a" {
		t.Fatalf("got project=%q zone=%q; want tenant-proj/us-central1-a", c.Project, c.Zone)
	}
	if c.File == nil {
		t.Fatal("expected non-nil c.File")
	}
	if c.Config != nil {
		t.Fatalf("expected nil c.Config; got %#v", c.Config)
	}
	if c.TokenSource == nil {
		t.Fatal("expected non-nil c.TokenSource")
	}

	// Verify Cloud.TokenSource caches tokens across repeated fetches even when
	// the caller passes an uncached TokenSource.
	ts := &countingTokenSource{
		tok: &oauth2.Token{
			AccessToken: "cached-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		},
	}
	cachedCloud, err := NewCloudWithTokenSource("v1", "tenant-proj", "us-central1-a", ts, "", "")
	if err != nil {
		t.Fatalf("NewCloudWithTokenSource(ts) failed: %v", err)
	}
	for i := 0; i < 2; i++ {
		tok, err := cachedCloud.TokenSource.Token()
		if err != nil {
			t.Fatalf("Token() attempt %d failed: %v", i, err)
		}
		if tok.AccessToken != "cached-token" {
			t.Fatalf("AccessToken = %q; want cached-token", tok.AccessToken)
		}
	}
	if got := ts.calls.Load(); got != 1 {
		t.Fatalf("underlying Token() called %d times; want 1 (reused)", got)
	}
}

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
