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

package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-filestore-csi-driver/pkg/cloud_provider/file"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureKlog(t *testing.T) func() string {
	t.Helper()
	buf := &syncBuffer{}
	klog.SetOutput(buf)
	klog.LogToStderr(false)
	t.Cleanup(func() {
		klog.LogToStderr(true)
		klog.SetOutput(os.Stderr)
	})
	return func() string {
		klog.Flush()
		return buf.String()
	}
}

func TestControllerFileServiceOptions(t *testing.T) {
	const volName = "projects/test-proj/locations/us-east4/volumePools/pool-1/volumes/vol-1"

	cases := []struct {
		name               string
		volumePools        bool
		regionalEndpoint   bool
		wantHost           string
		wantIgnoredWarning bool
		wantRegionalLog    bool
	}{
		{
			name:             "both_off",
			volumePools:      false,
			regionalEndpoint: false,
			wantHost:         "file.googleapis.com",
		},
		{
			name:             "volume_pools_on_regional_off",
			volumePools:      true,
			regionalEndpoint: false,
			wantHost:         "file.googleapis.com",
		},
		{
			name:               "regional_on_without_volume_pools_warns_and_ignores",
			volumePools:        false,
			regionalEndpoint:   true,
			wantHost:           "file.googleapis.com",
			wantIgnoredWarning: true,
		},
		{
			name:             "both_on_enables_regional_endpoints",
			volumePools:      true,
			regionalEndpoint: true,
			wantHost:         "file.us-east4.rep.googleapis.com",
			wantRegionalLog:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			readLogs := captureKlog(t)

			opts := controllerFileServiceOptions(tc.volumePools, tc.regionalEndpoint)

			var gotHost string
			httpClient := &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotHost = r.URL.Host
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"name":"` + volName + `","state":"HOT"}`)),
					}, nil
				}),
			}

			svc, err := file.NewGCFSService("test", httpClient, "", "", opts...)
			if err != nil {
				t.Fatalf("NewGCFSService() failed: %v", err)
			}
			if _, err := svc.GetVolumePoolVolume(t.Context(), volName); err != nil {
				t.Fatalf("GetVolumePoolVolume() failed: %v", err)
			}
			if gotHost != tc.wantHost {
				t.Errorf("request host = %q, want %q", gotHost, tc.wantHost)
			}

			logs := readLogs()
			hasWarning := strings.Contains(logs, "--feature-volume-pool-regional-endpoint=true is ignored because --feature-volume-pools is false")
			if hasWarning != tc.wantIgnoredWarning {
				t.Errorf("ignored warning present = %v, want %v; logs:\n%s", hasWarning, tc.wantIgnoredWarning, logs)
			}
			hasRegionalStartup := strings.Contains(logs, "Using Filestore regional endpoints")
			if hasRegionalStartup != tc.wantRegionalLog {
				t.Errorf("regional startup log present = %v, want %v; logs:\n%s", hasRegionalStartup, tc.wantRegionalLog, logs)
			}
		})
	}
}
