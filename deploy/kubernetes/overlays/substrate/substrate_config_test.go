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

package substrate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	csiDriverFile           = "csi_driver.yaml"
	serviceFile             = "service.yaml"
	externalVolumeClassTmpl = "../../../../examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl"
	filestoreDriverName     = "filestore.csi.storage.gke.io"
)

var dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func TestCsiDriverManifest(t *testing.T) {
	driver := readYAML(t, csiDriverFile)
	checkKeys(t, csiDriverFile, driver, "metadata", "driverName", "controllerEndpoint", "tls")

	meta := getObj(t, driver, "metadata")
	checkKeys(t, csiDriverFile+" metadata", meta, "name")
	name := getString(t, meta, "name")
	if !dns1123LabelRe.MatchString(name) {
		t.Errorf("%s metadata.name = %q, want a DNS-1123 label (no dots)", csiDriverFile, name)
	}

	if got := getString(t, driver, "driverName"); got != filestoreDriverName {
		t.Errorf("%s driverName = %q, want %q", csiDriverFile, got, filestoreDriverName)
	}

	svc := readYAML(t, serviceFile)
	svcName := getString(t, svc, "metadata", "name")
	svcNS := getString(t, svc, "metadata", "namespace")
	svcPorts := getList(t, svc, "spec", "ports")
	if len(svcPorts) != 1 {
		t.Fatalf("%s has %d ports, want 1", serviceFile, len(svcPorts))
	}
	svcPort := get(t, svcPorts, 0, "port")

	endpoint := getObj(t, driver, "controllerEndpoint")
	checkKeys(t, csiDriverFile+" controllerEndpoint", endpoint, "host", "port")
	wantHost := fmt.Sprintf("%s.%s.svc.cluster.local", svcName, svcNS)
	if got := getString(t, endpoint, "host"); got != wantHost {
		t.Errorf("%s controllerEndpoint.host = %q, want %q", csiDriverFile, got, wantHost)
	}
	if got := endpoint["port"]; got != svcPort {
		t.Errorf("%s controllerEndpoint.port = %v, want %v (from %s)", csiDriverFile, got, svcPort, serviceFile)
	}

	tlsCfg := getObj(t, driver, "tls")
	checkKeys(t, csiDriverFile+" tls", tlsCfg, "serverName")
	wantServerName := fmt.Sprintf("%s.%s.svc", svcName, svcNS)
	if got := getString(t, tlsCfg, "serverName"); got != wantServerName {
		t.Errorf("%s tls.serverName = %q, want %q (servicedns signer SAN)", csiDriverFile, got, wantServerName)
	}
}

func TestKustomizationExcludesSubstrateAPIResources(t *testing.T) {
	k := readYAML(t, kustomizationFile)
	for _, forbidden := range []string{"csi_driver_config.yaml", csiDriverFile} {
		if found := findStrings(k, forbidden); len(found) > 0 {
			t.Errorf("%s references %s (%v); Substrate v1.1 CsiDriver is registered via kubectl ate, not kustomize", kustomizationFile, forbidden, found)
		}
	}
}

func TestExternalVolumeClassTemplate(t *testing.T) {
	raw, err := os.ReadFile(externalVolumeClassTmpl)
	if err != nil {
		t.Fatalf("reading %s: %v", externalVolumeClassTmpl, err)
	}
	rendered := strings.NewReplacer(
		"<EXTERNAL_VOLUME_CLASS_NAME>", "substrate-volumepool",
		"<PROJECT_ID>", "test-proj",
		"<LOCATION>", "us-central1",
		"<VOLUMEPOOL_NAME>", "pool-1",
	).Replace(string(raw))

	evc := parseYAML(t, externalVolumeClassTmpl, []byte(rendered))
	checkKeys(t, externalVolumeClassTmpl, evc, "metadata", "csi")

	meta := getObj(t, evc, "metadata")
	checkKeys(t, externalVolumeClassTmpl+" metadata", meta, "name")
	if got := getString(t, meta, "name"); !dns1123LabelRe.MatchString(got) {
		t.Errorf("rendered metadata.name = %q, want DNS-1123 label", got)
	}

	csiCfg := getObj(t, evc, "csi")
	checkKeys(t, externalVolumeClassTmpl+" csi", csiCfg, "csiDriver", "parameters")

	driverName := getString(t, readYAML(t, csiDriverFile), "metadata", "name")
	csiDriverRef := getObj(t, csiCfg, "csiDriver")
	checkKeys(t, externalVolumeClassTmpl+" csi.csiDriver", csiDriverRef, "name")
	if got := getString(t, csiDriverRef, "name"); got != driverName {
		t.Errorf("csi.csiDriver.name = %q, want %q (from %s)", got, driverName, csiDriverFile)
	}

	params := getObj(t, csiCfg, "parameters")
	checkKeys(t, externalVolumeClassTmpl+" csi.parameters", params, "volume-pool")
	wantPool := "projects/test-proj/locations/us-central1/volumePools/pool-1"
	if got := getString(t, params, "volume-pool"); got != wantPool {
		t.Errorf("csi.parameters[volume-pool] = %q, want %q", got, wantPool)
	}
}

func TestDeployScript(t *testing.T) {
	setupFakeRepo := func(t *testing.T) (repoRoot, scriptPath string) {
		t.Helper()
		repoRoot = t.TempDir()
		overlayDir := filepath.Join(repoRoot, "deploy", "kubernetes", "overlays", "substrate")
		exampleDir := filepath.Join(repoRoot, "examples", "kubernetes", "substrate")
		if err := os.MkdirAll(overlayDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(exampleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"deploy.sh", "serviceaccount_patch.yaml.tmpl", csiDriverFile} {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(0o644)
			if f == "deploy.sh" {
				mode = 0o755
			}
			if err := os.WriteFile(filepath.Join(overlayDir, f), b, mode); err != nil {
				t.Fatal(err)
			}
		}
		b, err := os.ReadFile(externalVolumeClassTmpl)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(exampleDir, "externalvolumeclass.yaml.tmpl"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		return repoRoot, filepath.Join(overlayDir, "deploy.sh")
	}

	writeBin := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name        string
		args        []string
		env         []string
		noKubectlAt bool
		kubectlBody string
		wantErr     bool
		wantOutput  string
	}{
		{
			name:       "rejects legacy --storageclass-name flag",
			args:       []string{"--project-id", "p1", "--storageclass-name", "old-sc"},
			wantErr:    true,
			wantOutput: "--storageclass-name was removed",
		},
		{
			name:       "rejects legacy STORAGECLASS_NAME env var",
			args:       []string{"--project-id", "p1"},
			env:        []string{"STORAGECLASS_NAME=old-sc"},
			wantErr:    true,
			wantOutput: "STORAGECLASS_NAME was removed",
		},
		{
			name:        "fails when kubectl-ate is missing",
			args:        []string{"--project-id", "p1"},
			noKubectlAt: true,
			wantErr:     true,
			wantOutput:  "kubectl-ate is required",
		},
		{
			name: "creates CsiDriver and ExternalVolumeClass",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			kubectlBody: `
echo "kubectl $*"
if [[ "$1" == "ate" ]]; then
  cat >/dev/null || true
fi
`,
			wantOutput: "kubectl ate --preview create external-volume-class -f -",
		},
		{
			name: "fails with guidance when ExternalVolumes preview gate is disabled",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = FailedPrecondition desc = CreateCsiDriver requires the ExternalVolumes preview gate" >&2
  exit 1
fi
`,
			wantErr:    true,
			wantOutput: "does not have the ExternalVolumes preview gate enabled",
		},
		{
			name: "idempotent re-run when CsiDriver and matching ExternalVolumeClass already exist",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			kubectlBody: `
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = AlreadyExists desc = CsiDriver \"csi-filestore\" already exists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"create external-volume-class"* ]]; then
  cat >/dev/null
  echo "rpc error: code = AlreadyExists desc = ExternalVolumeClass my-vp already exists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get external-volume-class"* ]]; then
  echo '{"metadata":{"name":"my-vp"},"csi":{"csiDriver":{"name":"csi-filestore"},"parameters":{"volume-pool":"projects/p1/locations/us-central1/volumePools/vp1"}}}'
  exit 0
fi
`,
			wantOutput: "already exists with matching spec",
		},
		{
			name: "fails when existing ExternalVolumeClass points to a different VolumePool",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			kubectlBody: `
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"create external-volume-class"* ]]; then
  cat >/dev/null
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get external-volume-class"* ]]; then
  echo '{"metadata":{"name":"my-vp"},"csi":{"csiDriver":{"name":"csi-filestore"},"parameters":{"volume-pool":"projects/p1/locations/us-central1/volumePools/other-vp"}}}'
  exit 0
fi
`,
			wantErr:    true,
			wantOutput: "already exists with a different spec",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.name == "idempotent re-run when CsiDriver and matching ExternalVolumeClass already exist" ||
				tc.name == "fails when existing ExternalVolumeClass points to a different VolumePool") &&
				func() bool { _, err := exec.LookPath("jq"); return err != nil }() {
				t.Skip("jq not installed")
			}

			_, scriptPath := setupFakeRepo(t)
			binDir := t.TempDir()
			writeBin(t, binDir, "gcloud", "exit 0\n")
			writeBin(t, binDir, "kubectl", tc.kubectlBody)
			if !tc.noKubectlAt {
				writeBin(t, binDir, "kubectl-ate", "exit 0\n")
			}

			// Keep standard system tools (sed, jq, etc.) while stripping any real
			// kubectl-ate when testing the missing-binary branch.
			pathEnv := binDir + ":" + os.Getenv("PATH")
			if tc.noKubectlAt {
				pathEnv = binDir + ":/usr/bin:/bin"
			}

			cmd := exec.Command("bash", append([]string{scriptPath}, tc.args...)...)
			cmd.Env = append([]string{"PATH=" + pathEnv}, tc.env...)
			out, err := cmd.CombinedOutput()
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil; output:\n%s", out)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v; output:\n%s", err, out)
			}
			if tc.wantOutput != "" && !strings.Contains(string(out), tc.wantOutput) {
				t.Errorf("output does not contain %q;\ngot:\n%s", tc.wantOutput, out)
			}
		})
	}
}
