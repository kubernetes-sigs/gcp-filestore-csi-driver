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
	"net/http"
	"net/http/httptest"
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
