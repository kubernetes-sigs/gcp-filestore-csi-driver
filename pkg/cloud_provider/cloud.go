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

package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	computev1 "google.golang.org/api/compute/v1"
	"gopkg.in/gcfg.v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/compute"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
)

type Cloud struct {
	Config                *ConfigFile
	File                  file.Service
	Compute               compute.Service
	Project               string
	Zone                  string
	PSCEndpointSubnetwork string
	// TokenSource is reused by the Resource Manager tag manager so tag operations
	// share the driver's OAuth token cache. When nil, the tag manager falls back
	// to generating a source from Config, or fails closed if Config is also nil.
	TokenSource oauth2.TokenSource
}

type ConfigFile struct {
	Global ConfigGlobal `gcfg:"global"`
}

type ConfigGlobal struct {
	TokenURL         string `gcfg:"token-url"`
	TokenBody        string `gcfg:"token-body"`
	ProjectId        string `gcfg:"project-id"`
	Zone             string `gcfg:"zone"`
	NetworkName      string `gcfg:"network-name"`
	SubnetworkName   string `gcfg:"subnetwork-name"`
	NetworkProjectId string `gcfg:"network-project-id"`
	ApiEndpoint      string `gcfg:"api-endpoint"`
}

func NewCloud(ctx context.Context, version, configPath, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint, computeServiceEndpoint, pscEndpointSubnetwork string) (*Cloud, error) {
	configFile, err := maybeReadConfig(configPath)
	if err != nil {
		return nil, err
	}

	tokenSource, err := generateTokenSource(ctx, configFile)
	if err != nil {
		return nil, err
	}

	client, err := newOauthClient(ctx, tokenSource)
	if err != nil {
		return nil, err
	}

	file, err := file.NewGCFSService(version, client, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Filestore service: %w", err)
	}

	resolvedComputeEndpoint := ResolveComputeEndpoint(computeServiceEndpoint, configFile)
	computeSvc, err := compute.NewComputeService(version, client, resolvedComputeEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Compute service: %w", err)
	}

	project, zone, err := getProjectAndZone(configFile)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize project information: %w", err)
	}
	return &Cloud{
		Config:                configFile,
		File:                  file,
		Compute:               computeSvc,
		Project:               project,
		Zone:                  zone,
		PSCEndpointSubnetwork: pscEndpointSubnetwork,
		TokenSource:           tokenSource,
	}, nil
}

// defaultBaseTransport is shared across per-tenant HTTP clients so hundreds of
// tenants reuse one connection pool instead of allocating a transport per
// tenant. MaxIdleConnsPerHost is raised to 100 (matching Google Cloud Go SDK
// defaults) to avoid connection churn to file.googleapis.com under load, and
// ResponseHeaderTimeout bounds stalled upstream responses.
var defaultBaseTransport = sync.OnceValue(func() *http.Transport {
	var t *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		t = dt.Clone()
	} else {
		t = &http.Transport{}
	}
	t.MaxIdleConnsPerHost = 100
	t.ResponseHeaderTimeout = 60 * time.Second
	return t
})

// NewLazyOAuthHTTPClient wraps tokenSource over the shared base HTTP transport
// without eagerly fetching a token during construction.
func NewLazyOAuthHTTPClient(tokenSource oauth2.TokenSource) (*http.Client, error) {
	if tokenSource == nil {
		return nil, errors.New("tokenSource must not be nil")
	}
	return &http.Client{
		Transport: &oauth2.Transport{
			Source: oauth2.ReuseTokenSource(nil, tokenSource),
			Base:   defaultBaseTransport(),
		},
	}, nil
}

// NewCloudWithTokenSource constructs a Cloud client authenticated strictly with
// tokenSource over the shared base HTTP transport, skipping the blocking 30s
// initial token poll so per-tenant controllers spawn non-blockingly.
func NewCloudWithTokenSource(version, project, zone string, tokenSource oauth2.TokenSource, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint string) (*Cloud, error) {
	if project == "" {
		return nil, errors.New("project must not be empty")
	}
	if tokenSource == nil {
		return nil, errors.New("tokenSource must not be nil")
	}
	reusedTS := oauth2.ReuseTokenSource(nil, tokenSource)
	client, err := NewLazyOAuthHTTPClient(reusedTS)
	if err != nil {
		return nil, err
	}

	fs, err := file.NewGCFSService(version, client, primaryFilestoreServiceEndpoint, testFilestoreServiceEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Filestore service: %w", err)
	}

	return &Cloud{
		File:        fs,
		Project:     project,
		Zone:        zone,
		TokenSource: reusedTS,
	}, nil
}

// ResolveComputeEndpoint returns the Compute endpoint: CLI flag > gce.conf api-endpoint > "".
func ResolveComputeEndpoint(flagEndpoint string, config *ConfigFile) string {
	if ep := strings.TrimSpace(flagEndpoint); ep != "" {
		return ep
	}
	if config != nil {
		if ep := strings.TrimSpace(config.Global.ApiEndpoint); ep != "" {
			return ep
		}
	}
	return ""
}

func (c *Cloud) ValidateEndpointSubnetwork() error {
	if c != nil && (c.PSCEndpointSubnetwork != "" || (c.Config != nil && c.Config.Global.SubnetworkName != "")) {
		return nil
	}
	return fmt.Errorf("PSC endpoint subnetwork is not configured: set --psc-endpoint-subnetwork or subnetwork-name in cloud config")
}

var ErrInvalidSubnetwork = errors.New("invalid PSC endpoint subnetwork")

var (
	fullSubnetworkPathRegex = regexp.MustCompile(`^projects/([^/]+)/regions/([^/]+)/subnetworks/([^/]+)$`)
	computeURLPrefixRegex   = regexp.MustCompile(`^/compute/[a-zA-Z0-9_-]+$`)
)

// ResolveEndpointSubnetworkWithOverride resolves the regional subnetwork path using precedence:
// scSubnetwork > --psc-endpoint-subnetwork > gce.conf subnetwork-name.
func (c *Cloud) ResolveEndpointSubnetworkWithOverride(region, scSubnetwork string) (string, error) {
	if trimmed := strings.TrimSpace(scSubnetwork); trimmed != "" {
		return c.resolveSubnetworkOverride(region, trimmed)
	}
	if scSubnetwork != "" {
		return "", fmt.Errorf("%w: psc-endpoint-subnetwork must not be whitespace", ErrInvalidSubnetwork)
	}
	raw := ""
	if c != nil {
		if raw = c.PSCEndpointSubnetwork; raw == "" && c.Config != nil {
			raw = c.Config.Global.SubnetworkName
		}
	}
	if raw == "" {
		return "", fmt.Errorf("PSC endpoint subnetwork is not configured: set StorageClass parameter psc-endpoint-subnetwork, --psc-endpoint-subnetwork flag, or subnetwork-name in cloud config")
	}
	return c.qualifySubnetwork(region, raw)
}

func (c *Cloud) resolveSubnetworkOverride(region, raw string) (string, error) {
	if strings.ContainsAny(raw, " \t\n\r") {
		return "", fmt.Errorf("%w: subnetwork %q must not contain whitespace", ErrInvalidSubnetwork, raw)
	}
	rel := raw
	if strings.HasPrefix(raw, "https://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") || (u.RawPath != "" && u.RawPath != u.Path) {
			return "", fmt.Errorf("%w: invalid subnetwork URL %q", ErrInvalidSubnetwork, raw)
		}
		idx := strings.Index(u.Path, "/projects/")
		if idx < 0 || (idx > 0 && !computeURLPrefixRegex.MatchString(u.Path[:idx])) {
			return "", fmt.Errorf("%w: invalid compute subnetwork URL %q", ErrInvalidSubnetwork, raw)
		}
		rel = u.Path[idx+1:]
	} else if !strings.HasPrefix(raw, "projects/") {
		if strings.ContainsAny(raw, "/:") {
			return "", fmt.Errorf("%w: invalid subnetwork %q", ErrInvalidSubnetwork, raw)
		}
		return c.qualifySubnetwork(region, raw)
	}
	m := fullSubnetworkPathRegex.FindStringSubmatch(rel)
	if m == nil || strings.ContainsAny(m[1], " \t\n\r") || strings.Count(m[1], ":") > 1 ||
		strings.HasPrefix(m[1], ":") || strings.HasSuffix(m[1], ":") ||
		strings.ContainsAny(m[2], ": \t\n\r") || strings.ContainsAny(m[3], ": \t\n\r") {
		return "", fmt.Errorf("%w: invalid subnetwork %q", ErrInvalidSubnetwork, raw)
	}
	if region != "" && m[2] != region {
		return "", fmt.Errorf("%w: subnetwork region %q does not match instance region %q", ErrInvalidSubnetwork, m[2], region)
	}
	return raw, nil
}

func (c *Cloud) qualifySubnetwork(region, raw string) (string, error) {
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "projects/") {
		return raw, nil
	}
	netProject := c.NetworkProjectID()
	if netProject == "" {
		return "", fmt.Errorf("project ID is required to resolve subnetwork %q", raw)
	}
	if strings.HasPrefix(raw, "regions/") {
		return fmt.Sprintf("projects/%s/%s", netProject, raw), nil
	}
	if region == "" {
		return "", fmt.Errorf("region is required to resolve short subnetwork name %q", raw)
	}
	return fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", netProject, region, raw), nil
}

func (c *Cloud) ResolveEndpointSubnetwork(region string) (string, error) {
	if err := c.ValidateEndpointSubnetwork(); err != nil {
		return "", err
	}
	return c.ResolveEndpointSubnetworkWithOverride(region, "")
}

func (c *Cloud) NetworkName() string {
	if c == nil || c.Config == nil {
		return ""
	}
	return c.Config.Global.NetworkName
}

func (c *Cloud) NetworkProjectID() string {
	if c == nil {
		return ""
	}
	if c.Config != nil && c.Config.Global.NetworkProjectId != "" {
		return c.Config.Global.NetworkProjectId
	}
	return c.Project
}

func (c *Cloud) ResolveFilestoreNetwork(scNetwork string) string {
	if scNetwork == "" {
		scNetwork = "default"
	}
	if strings.HasPrefix(scNetwork, "https://") || strings.HasPrefix(scNetwork, "projects/") {
		return scNetwork
	}
	if c != nil && c.Config != nil && c.Config.Global.NetworkProjectId != "" {
		return fmt.Sprintf("projects/%s/global/networks/%s", c.Config.Global.NetworkProjectId, scNetwork)
	}
	return scNetwork
}

func (c *Cloud) ResolveComputeNetwork(scNetwork string) string {
	if scNetwork == "" {
		scNetwork = c.NetworkName()
	}
	if scNetwork == "" || strings.HasPrefix(scNetwork, "https://") || strings.HasPrefix(scNetwork, "projects/") {
		return scNetwork
	}
	if netProject := c.NetworkProjectID(); netProject != "" {
		return fmt.Sprintf("projects/%s/global/networks/%s", netProject, scNetwork)
	}
	return ""
}

func maybeReadConfig(configPath string) (*ConfigFile, error) {
	if configPath == "" {
		return nil, nil
	}

	reader, err := os.Open(configPath)
	if err != nil {
		return nil, fmt.Errorf("couldn't open cloud provider configuration at %s: %w", configPath, err)
	}
	defer reader.Close()

	cfg := &ConfigFile{}
	if err := gcfg.FatalOnly(gcfg.ReadInto(cfg, reader)); err != nil {
		return nil, fmt.Errorf("couldn't read cloud provider configuration at %s: %w", configPath, err)
	}
	klog.Infof("Config file read %#v", cfg)
	return cfg, nil
}

func generateTokenSource(ctx context.Context, configFile *ConfigFile) (oauth2.TokenSource, error) {
	// If configFile.Global.TokenURL is defined use AltTokenSource
	if configFile != nil && configFile.Global.TokenURL != "" && configFile.Global.TokenURL != "nil" {
		tokenSource := NewAltTokenSource(configFile.Global.TokenURL, configFile.Global.TokenBody)
		klog.Infof("Using AltTokenSource %#v", tokenSource)
		return tokenSource, nil
	}

	// Use DefaultTokenSource
	tokenSource, err := google.DefaultTokenSource(
		ctx,
		computev1.CloudPlatformScope)

	// DefaultTokenSource relies on GOOGLE_APPLICATION_CREDENTIALS env var being set.
	if gac, ok := os.LookupEnv("GOOGLE_APPLICATION_CREDENTIALS"); ok {
		klog.Infof("GOOGLE_APPLICATION_CREDENTIALS env var set %v", gac)
	} else {
		klog.Warningf("GOOGLE_APPLICATION_CREDENTIALS env var not set")
	}
	klog.Infof("Using DefaultTokenSource %#v", tokenSource)

	return tokenSource, err
}

func newOauthClient(ctx context.Context, tokenSource oauth2.TokenSource) (*http.Client, error) {
	if err := wait.PollImmediate(5*time.Second, 30*time.Second, func() (bool, error) {
		if _, err := tokenSource.Token(); err != nil {
			klog.Errorf("error fetching initial token: %v", err.Error())
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, err
	}

	return oauth2.NewClient(ctx, tokenSource), nil
}

// getProjectAndZone fetches project and zone information from either the configFile or metadata server.
// The lookup is first done in configFile contents and then metadata server.
func getProjectAndZone(config *ConfigFile) (string, string, error) {
	var err error
	var zone string
	if config == nil || config.Global.Zone == "" {
		zone, err = metadata.Zone()
		if err != nil {
			return "", "", err
		}
		klog.Infof("Using GCP zone from the Metadata server: %q", zone)
	} else {
		zone = config.Global.Zone
		klog.Infof("Using GCP zone from the local GCE cloud provider config file: %q", zone)
	}

	var projectID string
	if config == nil || config.Global.ProjectId == "" {
		// Project ID is not available from the local GCE cloud provider config file.
		// This could happen if the driver is not running in the master VM.
		// Defaulting to project ID from the Metadata server.
		projectID, err = metadata.ProjectID()
		if err != nil {
			return "", "", err
		}
		klog.Infof("Using GCP project ID %q from the Metadata server", projectID)
	} else {
		projectID = config.Global.ProjectId
		klog.Infof("Using GCP project ID %q from the local GCE cloud provider config file: %#v", config, projectID)
	}

	return projectID, zone, nil
}
