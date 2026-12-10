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
	csiDriverConfigFile     = "csi_driver_config.yaml"
	serviceFile             = "service.yaml"
	externalVolumeClassTmpl = "../../../../examples/kubernetes/substrate/externalvolumeclass.yaml.tmpl"
	storageClassTmpl        = "../../../../examples/kubernetes/substrate/storageclass.yaml.tmpl"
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

func TestCsiDriverConfigMatchesCsiDriver(t *testing.T) {
	v11 := readYAML(t, csiDriverFile)
	v10 := readYAML(t, csiDriverConfigFile)

	if got := getString(t, v10, "apiVersion"); got != "ate.dev/v1" {
		t.Errorf("%s apiVersion = %q, want %q", csiDriverConfigFile, got, "ate.dev/v1")
	}
	if got, want := getString(t, v10, "spec", "driverName"), getString(t, v11, "driverName"); got != want {
		t.Errorf("%s driverName = %q, want %q (from %s)", csiDriverConfigFile, got, want, csiDriverFile)
	}
	if got, want := getString(t, v10, "spec", "tls", "serverName"), getString(t, v11, "tls", "serverName"); got != want {
		t.Errorf("%s tls.serverName = %q, want %q (from %s)", csiDriverConfigFile, got, want, csiDriverFile)
	}
	wantEndpoint := fmt.Sprintf("tcp://%s:%v", getString(t, v11, "tls", "serverName"), get(t, v11, "controllerEndpoint", "port"))
	if got := getString(t, v10, "spec", "controllerEndpoint"); got != wantEndpoint {
		t.Errorf("%s controllerEndpoint = %q, want %q", csiDriverConfigFile, got, wantEndpoint)
	}
}

func TestDeployScriptConstantsMatchCsiDriver(t *testing.T) {
	driver := readYAML(t, csiDriverFile)
	b, err := os.ReadFile("deploy.sh")
	if err != nil {
		t.Fatalf("reading deploy.sh: %v", err)
	}
	script := string(b)

	want := map[string]string{
		"CSI_DRIVER_NAME":     getString(t, driver, "metadata", "name"),
		"CSI_DRIVER_ID":       getString(t, driver, "driverName"),
		"CSI_CONTROLLER_HOST": getString(t, driver, "controllerEndpoint", "host"),
		"CSI_CONTROLLER_PORT": fmt.Sprintf("%v", get(t, driver, "controllerEndpoint", "port")),
		"CSI_TLS_SERVER_NAME": getString(t, driver, "tls", "serverName"),
	}
	for k, wantVal := range want {
		re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(k) + `="?([^"\n]+)"?$`)
		m := re.FindStringSubmatch(script)
		if m == nil {
			t.Errorf("deploy.sh does not define %s", k)
			continue
		}
		if m[1] != wantVal {
			t.Errorf("deploy.sh %s = %q, want %q (from %s)", k, m[1], wantVal, csiDriverFile)
		}
	}
}

func TestKustomizationExcludesSubstrateAPIResources(t *testing.T) {
	k := readYAML(t, kustomizationFile)
	for _, forbidden := range []string{csiDriverConfigFile, csiDriverFile} {
		if found := findStrings(k, forbidden); len(found) > 0 {
			t.Errorf("%s references %s (%v); deploy.sh registers Substrate resources based on cluster version", kustomizationFile, forbidden, found)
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
		for _, f := range []string{"deploy.sh", "serviceaccount_patch.yaml.tmpl", csiDriverFile, csiDriverConfigFile} {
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
		for _, tmpl := range []struct{ src, dst string }{
			{externalVolumeClassTmpl, "externalvolumeclass.yaml.tmpl"},
			{storageClassTmpl, "storageclass.yaml.tmpl"},
		} {
			b, err := os.ReadFile(tmpl.src)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(exampleDir, tmpl.dst), b, 0o644); err != nil {
				t.Fatal(err)
			}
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
		name         string
		args         []string
		env          []string
		noKubectlAte bool
		hideJQ       bool
		needsJQ      bool
		kubectlBody  string
		wantErr      bool
		wantOutput   []string
		forbidOutput []string
	}{
		{
			name:         "v1.0.x cluster without kubectl-ate applies CSIDriverConfig and StorageClass",
			args:         []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--storageclass-name", "my-sc"},
			noKubectlAte: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
# The StorageClass doesn't exist yet. deploy_sh_test.go covers existing classes.
if [[ "$1 $2" == "get storageclass" ]]; then
  exit 0
fi
echo "kubectl $*"
if [[ "$*" == *"apply -f -"* ]]; then
  cat >/dev/null
fi
`,
			wantOutput:   []string{"Applying Substrate CSIDriverConfig CRD", "csi_driver_config.yaml", "Creating StorageClass 'my-sc'", "Deployment complete!"},
			forbidOutput: []string{"create csi-driver"},
		},
		{
			name: "v1.0.x cluster where ate-api-server returns Unimplemented falls back to CSIDriverConfig",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "rpc error: code = Unimplemented desc = unknown method ListCsiDrivers" >&2
  exit 1
fi
echo "kubectl $*"
`,
			wantOutput:   []string{"Applying Substrate CSIDriverConfig CRD", "csi_driver_config.yaml"},
			forbidOutput: []string{"create csi-driver"},
		},
		{
			name: "v1.0.x cluster with v1.0.x kubectl-ate that exits 1 with unknown subcommand uses CSIDriverConfig and warns",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo 'Error: unknown subcommand "csi-drivers" for "kubectl-ate get"' >&2
  exit 1
fi
echo "kubectl $*"
`,
			wantOutput:   []string{"does not support 'csi-drivers'", "Applying Substrate CSIDriverConfig CRD"},
			forbidOutput: []string{"create csi-driver"},
		},
		{
			name: "v1.0.x cluster with old kubectl-ate that prints help on exit 0 uses CSIDriverConfig and warns",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "Display one or many resources"
  exit 0
fi
echo "kubectl $*"
`,
			wantOutput:   []string{"does not support 'csi-drivers'", "Applying Substrate CSIDriverConfig CRD"},
			forbidOutput: []string{"create csi-driver"},
		},
		{
			name: "fresh v1.1+ cluster registers CsiDriver and ExternalVolumeClass even with stderr warning on probe",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "Warning: using shared identity" >&2
  echo "{}"
  exit 0
fi
echo "kubectl $*"
if [[ "$1" == "ate" && "$*" == *"-f -"* ]]; then
  cat >/dev/null
fi
`,
			wantOutput:   []string{"kubectl ate --preview create csi-driver", "kubectl ate --preview create external-volume-class -f -", "Deployment complete!"},
			forbidOutput: []string{"csi_driver_config.yaml", "Creating StorageClass"},
		},
		{
			name: "upgraded v1.1+ cluster with leftover CRD uses CsiDriver API instead of CRD",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo '{"csiDrivers":[]}'
  exit 0
fi
echo "kubectl $*"
if [[ "$1" == "ate" && "$*" == *"-f -"* ]]; then
  cat >/dev/null
fi
`,
			wantOutput:   []string{"ignoring leftover csidriverconfigs.ate.dev CRD", "kubectl ate --preview create csi-driver", "kubectl ate --preview create external-volume-class -f -"},
			forbidOutput: []string{"csi_driver_config.yaml", "Creating StorageClass"},
		},
		{
			name: "v1.1+ cluster ignores --replace-storageclass with a note",
			args: []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp", "--replace-storageclass"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
echo "kubectl $*"
if [[ "$1" == "ate" && "$*" == *"-f -"* ]]; then
  cat >/dev/null
fi
`,
			wantOutput:   []string{"applies only to Substrate v1.0.x StorageClasses; ignoring it", "kubectl ate --preview create external-volume-class -f -", "Deployment complete!"},
			forbidOutput: []string{"get storageclass", "replace --force"},
		},
		{
			name:         "fails when neither CsiDriver API nor CSIDriverConfig CRD is available",
			args:         []string{"--project-id", "p1"},
			noKubectlAte: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
`,
			wantErr:      true,
			wantOutput:   []string{"Neither the Substrate v1.1+ CsiDriver API nor the v1.0.x csidriverconfigs.ate.dev CRD is available"},
			forbidOutput: []string{"Configuring Service Account", "Applying Substrate Filestore CSI Driver Overlay"},
		},
		{
			name: "fails loudly on PermissionDenied during CsiDriver API probe instead of falling back",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "rpc error: code = PermissionDenied desc = caller lacks permission" >&2
  exit 1
fi
`,
			wantErr:      true,
			wantOutput:   []string{"Failed to probe Substrate CsiDriver API", "PermissionDenied"},
			forbidOutput: []string{"csi_driver_config.yaml"},
		},
		{
			name: "rejects --storageclass-name on Substrate v1.1+ cluster",
			args: []string{"--project-id", "p1", "--storageclass-name", "old-sc"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
`,
			wantErr:      true,
			wantOutput:   []string{"--storageclass-name / STORAGECLASS_NAME is only for Substrate v1.0.x"},
			forbidOutput: []string{"Configuring Service Account", "Applying Substrate Filestore CSI Driver Overlay"},
		},
		{
			name:         "rejects --external-volume-class on Substrate v1.0.x cluster",
			args:         []string{"--project-id", "p1", "--external-volume-class", "my-vp"},
			noKubectlAte: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 0
fi
`,
			wantErr:      true,
			wantOutput:   []string{"--external-volume-class / EXTERNAL_VOLUME_CLASS requires Substrate v1.1+"},
			forbidOutput: []string{"Configuring Service Account", "Applying Substrate Filestore CSI Driver Overlay"},
		},
		{
			name: "fails with guidance when ExternalVolumes preview gate is disabled",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = FailedPrecondition desc = CreateCsiDriver requires the ExternalVolumes preview gate and the Ate-Preview-Allowed header" >&2
  exit 1
fi
`,
			wantErr:    true,
			wantOutput: []string{"does not have the ExternalVolumes preview gate enabled"},
		},
		{
			name: "fails with guidance when another CsiDriver already registers driver_name",
			args: []string{"--project-id", "p1"},
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = FailedPrecondition desc = CsiDriver for driver_name \"filestore.csi.storage.gke.io\" already exists" >&2
  exit 1
fi
`,
			wantErr:    true,
			wantOutput: []string{"Another CsiDriver already registers 'filestore.csi.storage.gke.io'"},
		},
		{
			name:    "reconciles drifted mutable fields on existing CsiDriver via update",
			args:    []string{"--project-id", "p1"},
			needsJQ: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = AlreadyExists desc = CsiDriver \"csi-filestore\" already exists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-driver csi-filestore"* ]]; then
  echo '{"metadata":{"name":"csi-filestore","uid":"u1","version":"2"},"driverName":"filestore.csi.storage.gke.io","controllerEndpoint":{"host":"old.host","port":9999}}'
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"update csi-driver -f -"* ]]; then
  echo "UPDATED: $(cat)"
  exit 0
fi
`,
			wantOutput: []string{"exists with different endpoint or TLS config; updating", `"uid": "u1"`, `"version": "2"`, `"port": 10000`},
		},
		{
			name:    "fails when existing CsiDriver has different immutable driverName",
			args:    []string{"--project-id", "p1"},
			needsJQ: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-driver csi-filestore"* ]]; then
  echo '{"metadata":{"name":"csi-filestore","uid":"u1","version":"1"},"driverName":"other.csi.driver"}'
  exit 0
fi
`,
			wantErr:    true,
			wantOutput: []string{"immutable driverName 'other.csi.driver'"},
		},
		{
			name:    "idempotent re-run when CsiDriver and matching ExternalVolumeClass already exist",
			args:    []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			needsJQ: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-driver csi-filestore"* ]]; then
  echo '{"metadata":{"name":"csi-filestore","uid":"u1","version":"1"},"driverName":"filestore.csi.storage.gke.io","controllerEndpoint":{"host":"csi-filestore-controller.gcp-filestore-csi-driver.svc.cluster.local","port":10000},"tls":{"serverName":"csi-filestore-controller.gcp-filestore-csi-driver.svc"}}'
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create external-volume-class"* ]]; then
  cat >/dev/null
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get external-volume-class"* ]]; then
  echo '{"metadata":{"name":"my-vp"},"csi":{"csiDriver":{"name":"csi-filestore"},"parameters":{"volume-pool":"projects/p1/locations/us-central1/volumePools/vp1"}}}'
  exit 0
fi
`,
			wantOutput: []string{"CsiDriver 'csi-filestore' already exists with matching spec", "ExternalVolumeClass 'my-vp' already exists with matching spec", "Deployment complete!"},
		},
		{
			name:    "fails when existing ExternalVolumeClass has extra parameters or mountOptions",
			args:    []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			needsJQ: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create external-volume-class"* ]]; then
  cat >/dev/null
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get external-volume-class"* ]]; then
  echo '{"metadata":{"name":"my-vp"},"csi":{"csiDriver":{"name":"csi-filestore"},"parameters":{"volume-pool":"projects/p1/locations/us-central1/volumePools/vp1","extra":"1"},"mountOptions":["nolock"]}}'
  exit 0
fi
`,
			wantErr:      true,
			wantOutput:   []string{"already exists with a different spec"},
			forbidOutput: []string{"Deployment complete!"},
		},
		{
			name:   "fails non-zero when ExternalVolumeClass already exists and jq is missing",
			args:   []string{"--project-id", "p1", "--volumepool-location", "us-central1", "--volumepool-name", "vp1", "--external-volume-class", "my-vp"},
			hideJQ: true,
			kubectlBody: `
if [[ "$*" == "get crd csidriverconfigs.ate.dev" ]]; then
  exit 1
fi
if [[ "$1" == "ate" && "$*" == *"get csi-drivers"* ]]; then
  echo "{}"
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create csi-driver"* ]]; then
  exit 0
fi
if [[ "$1" == "ate" && "$*" == *"create external-volume-class"* ]]; then
  cat >/dev/null
  echo "rpc error: code = AlreadyExists" >&2
  exit 1
fi
`,
			wantErr:      true,
			wantOutput:   []string{"jq is required to verify"},
			forbidOutput: []string{"Deployment complete!"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.needsJQ {
				if _, err := exec.LookPath("jq"); err != nil {
					t.Skip("jq not installed")
				}
			}

			_, scriptPath := setupFakeRepo(t)
			binDir := t.TempDir()
			writeBin(t, binDir, "gcloud", "exit 0\n")
			writeBin(t, binDir, "kubectl", tc.kubectlBody)
			if !tc.noKubectlAte {
				writeBin(t, binDir, "kubectl-ate", "exit 0\n")
			}

			pathEnv := binDir + ":" + os.Getenv("PATH")
			if tc.noKubectlAte {
				pathEnv = binDir + ":/usr/bin:/bin"
			}
			if tc.hideJQ {
				// Build a minimal PATH with only the standard tools deploy.sh needs, excluding jq.
				for _, tool := range []string{"bash", "cat", "dirname", "grep", "mktemp", "rm", "sed"} {
					if p, err := exec.LookPath(tool); err == nil {
						_ = os.Symlink(p, filepath.Join(binDir, tool))
					}
				}
				pathEnv = binDir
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
			for _, want := range tc.wantOutput {
				if !strings.Contains(string(out), want) {
					t.Errorf("output does not contain %q;\ngot:\n%s", want, out)
				}
			}
			for _, forbid := range tc.forbidOutput {
				if strings.Contains(string(out), forbid) {
					t.Errorf("output unexpectedly contains %q;\ngot:\n%s", forbid, out)
				}
			}
		})
	}
}
