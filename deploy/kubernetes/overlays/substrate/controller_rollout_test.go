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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	// baseControllerFile is the base controller Deployment that overlays patch.
	baseControllerFile = "../../base/controller/controller.yaml"
	baseCSIDriverFile  = "../../base/controller/csi_driver.yaml"
	baseNodeFile       = "../../base/node_linux/node.yaml"
	controllerName     = "gcp-filestore-csi-controller"
	csiDriverName      = "filestore.csi.storage.gke.io"
)

// TestControllerRunsOnePod checks that every overlay enabling
// --feature-volume-pools=true keeps a single controller replica and disables
// rollout surge pods (type: RollingUpdate, maxSurge: 0, maxUnavailable: 1).
// Publishing a VolumePool volume reads its IP ACLs and writes them back whole,
// and only a lock in the controller process serializes changes to one volume.
// Note that RollingUpdate does not wait for a terminating pod to finish
// exiting; Recreate is avoided because kubectl apply fails on existing
// Deployments when kustomize drops rollingUpdate: null.
func TestControllerRunsOnePod(t *testing.T) {
	base := readYAMLMap(t, baseControllerFile)
	if got := yamlGet(t, base, "spec", "replicas"); got != float64(1) {
		t.Errorf("%s: spec.replicas = %v, want 1", baseControllerFile, got)
	}
	if baseSpec, ok := base["spec"].(map[string]any); ok {
		if baseStrategy, ok := baseSpec["strategy"].(map[string]any); ok {
			if typ, ok := baseStrategy["type"]; ok && typ != "RollingUpdate" {
				t.Errorf("%s: spec.strategy.type = %v, want RollingUpdate (or unset)", baseControllerFile, typ)
			}
		}
	}

	kustFiles, err := filepath.Glob("../*/kustomization.yaml")
	if err != nil {
		t.Fatalf("glob overlay kustomizations: %v", err)
	}
	checkedOverlays := map[string]bool{}
	for _, kustFile := range kustFiles {
		overlayDir := filepath.Dir(kustFile)
		overlayName := filepath.Base(overlayDir)
		summary := inspectOverlay(t, overlayDir)
		if !summary.enablesVolumePools {
			continue
		}
		checkedOverlays[overlayName] = true
		t.Run(overlayName, func(t *testing.T) {
			for _, src := range summary.replicaOverrides {
				t.Errorf("%s overrides replicas for %s; keep base replicas: 1", src, controllerName)
			}
			for _, src := range summary.hpaResources {
				t.Errorf("%s defines a HorizontalPodAutoscaler targeting %s", src, controllerName)
			}
			for _, src := range summary.controllerJSON6902 {
				t.Errorf("%s applies a JSON6902 patch targeting %s; use strategic merge patches guarded by this test", src, controllerName)
			}
			// Validate all controller patches in base-to-overlay merge order so
			// child overlays inheriting from a guarded VolumePool overlay pass
			// unless they override replicas or strategy to an unsafe setting.
			var effectiveStrategy *overlayPatchDoc
			for i := range summary.controllerPatches {
				p := &summary.controllerPatches[i]
				spec, _ := p.doc["spec"].(map[string]any)
				if spec == nil {
					continue
				}
				if replicas, ok := spec["replicas"]; ok {
					t.Errorf("%s sets spec.replicas to %v; keep base replicas: 1", p.source, replicas)
				}
				if _, hasStrategy := spec["strategy"]; hasStrategy {
					effectiveStrategy = p
					checkOverlayRolloutPatch(t, p.source, p.doc)
				}
			}
			if effectiveStrategy == nil {
				t.Errorf("overlay %s enables --feature-volume-pools without setting spec.strategy (type: RollingUpdate, maxSurge: 0, maxUnavailable: 1)", overlayName)
			}
		})
	}

	// Also ensure no controller_patch.yaml enabling --feature-volume-pools was
	// accidentally dropped from its overlay's kustomization.yaml.
	patches, err := filepath.Glob("../*/controller_patch.yaml")
	if err != nil {
		t.Fatalf("glob controller patches: %v", err)
	}
	for _, patchFile := range patches {
		patch := readYAMLMap(t, patchFile)
		if !enablesVolumePools(patch) {
			continue
		}
		overlayName := filepath.Base(filepath.Dir(patchFile))
		if !checkedOverlays[overlayName] {
			t.Errorf("%s enables --feature-volume-pools but is not referenced by %s", patchFile, filepath.Join(filepath.Dir(patchFile), "kustomization.yaml"))
		}
	}

	for _, required := range []string{"substrate", "volumepool"} {
		if !checkedOverlays[required] {
			t.Errorf("expected overlay %q to be audited for --feature-volume-pools rollout policy", required)
		}
	}
}

// TestVolumePoolOverlaysLeaveWarmOff checks that:
//   - the base CSIDriver keeps attachRequired: false and no overlay (via
//     resources, strategic-merge patches, or JSON6902 patches) flips or removes
//     spec.attachRequired (so Kubernetes never publishes Volume Pool volumes);
//   - neither the base controller Deployment nor the base node DaemonSet
//     mentions --feature-volume-pool-warm; and
//   - no overlay resource, controller/node patch (referenced or unreferenced),
//     or JSON6902 patch mentions --feature-volume-pool-warm (not even =false,
//     which exits at startup on older driver images).
func TestVolumePoolOverlaysLeaveWarmOff(t *testing.T) {
	csiDriver := readYAMLMap(t, baseCSIDriverFile)
	if got := yamlGet(t, csiDriver, "spec", "attachRequired"); got != false {
		t.Errorf("%s: spec.attachRequired = %v, want false", baseCSIDriverFile, got)
	}
	// inspectOverlay stops before ../../base, so check the base controller and
	// base node DaemonSet too: a flag there reaches every overlay.
	for _, baseFile := range []string{baseControllerFile, baseNodeFile} {
		if containsFlag(readYAMLMap(t, baseFile), "feature-volume-pool-warm") {
			t.Errorf("%s sets --feature-volume-pool-warm for every overlay, including overlays pinned to older images or Kubernetes overlays", baseFile)
		}
	}

	kustFiles, err := filepath.Glob("../*/kustomization.yaml")
	if err != nil {
		t.Fatalf("glob overlay kustomizations: %v", err)
	}
	checkedVolumePools := map[string]bool{}
	for _, kustFile := range kustFiles {
		overlayDir := filepath.Dir(kustFile)
		overlayName := filepath.Base(overlayDir)
		summary := inspectOverlay(t, overlayDir)
		for _, item := range summary.allDocs {
			if containsFlag(item.val, "feature-volume-pool-warm") {
				t.Errorf("%s sets --feature-volume-pool-warm, which breaks overlays pinned to images predating the flag or Kubernetes overlays", item.source)
			}
		}
		for _, r := range summary.csiDriverResources {
			spec, _ := r.doc["spec"].(map[string]any)
			if spec == nil || spec["attachRequired"] != false {
				t.Errorf("%s defines CSIDriver without spec.attachRequired: false", r.source)
			}
		}
		for _, p := range summary.csiDriverPatches {
			spec, _ := p.doc["spec"].(map[string]any)
			if spec != nil {
				if val, exists := spec["attachRequired"]; exists && val != false {
					t.Errorf("%s sets CSIDriver spec.attachRequired = %v, want false", p.source, val)
				}
			}
		}
		for _, jp := range summary.csiDriverJSON6902 {
			checkCSIDriverJSON6902Patch(t, jp.source, jp.val)
		}
		if !summary.enablesVolumePools {
			continue
		}
		checkedVolumePools[overlayName] = true
		if len(summary.controllerPatches) == 0 {
			t.Errorf("overlay %s enables --feature-volume-pools without a controller patch", overlayName)
		}
	}
	for _, pattern := range []string{"../*/controller_patch.yaml", "../*/node_patch.yaml"} {
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatalf("glob %s: %v", pattern, err)
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("reading %s: %v", f, err)
			}
			for _, val := range decodeYAMLValues(t, f, data) {
				if containsFlag(val, "feature-volume-pool-warm") {
					t.Errorf("%s sets --feature-volume-pool-warm, which breaks overlays pinned to images predating the flag or Kubernetes overlays", f)
				}
			}
		}
	}
	for _, required := range []string{"substrate", "volumepool"} {
		if !checkedVolumePools[required] {
			t.Errorf("expected overlay %q to be audited for --feature-volume-pool-warm", required)
		}
	}
}

// TestRollbackScriptInREADME extracts the rollback script from README.md,
// syntax-checks it with bash (and zsh when installed), and executes it against
// stub gcloud and curl binaries to verify pagination, auth-via-stdin,
// state-aware PATCHes (?updateMask=state,ipAcls for WARM vs ?updateMask=ipAcls
// for HOT/STATE_UNSPECIFIED/unset with mountPoint), ipAcls payload fields,
// stderr warnings for skipped COLD/CREATING/mountPoint-less volumes, and
// non-zero exit when a PATCH fails.
func TestRollbackScriptInREADME(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("reading README.md: %v", err)
	}
	script := extractSectionBashBlock(t, string(data), "### Rolling back to a driver without publishing")
	if script == "" {
		t.Fatalf("could not find bash rollback script under rollback section in README.md")
	}

	shells := []string{"bash"}
	if zshPath, err := exec.LookPath("zsh"); err == nil && zshPath != "" {
		shells = append(shells, "zsh")
	}

	// 1. Unconditional syntax check (does not require jq).
	syntaxScript := filepath.Join(t.TempDir(), "rollback.sh")
	if err := os.WriteFile(syntaxScript, []byte(script), 0700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	for _, shell := range shells {
		t.Run("syntax/"+shell, func(t *testing.T) {
			if out, err := exec.Command(shell, "-n", syntaxScript).CombinedOutput(); err != nil {
				t.Fatalf("%s -n failed: %v\n%s", shell, err, out)
			}
		})
	}

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not in PATH; skipping rollback script execution test")
	}

	wantACL := map[string]any{
		"ipRanges":        []any{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"},
		"accessMode":      "READ_WRITE",
		"squashMode":      "NO_ROOT_SQUASH",
		"securityFlavors": []any{"AUTH_SYS"},
	}

	for _, shell := range shells {
		t.Run("exec/"+shell, func(t *testing.T) {
			tmpDir := t.TempDir()
			scriptFile := filepath.Join(tmpDir, "rollback.sh")
			if err := os.WriteFile(scriptFile, []byte(script), 0700); err != nil {
				t.Fatalf("write script: %v", err)
			}

			binDir := filepath.Join(tmpDir, "bin")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				t.Fatalf("mkdir bin: %v", err)
			}
			gcloudStub := "#!/usr/bin/env bash\necho fake-token\n"
			if err := os.WriteFile(filepath.Join(binDir, "gcloud"), []byte(gcloudStub), 0755); err != nil {
				t.Fatalf("write gcloud stub: %v", err)
			}
			curlStub := `#!/usr/bin/env bash
set -euo pipefail
STDIN_CFG="$(cat)"
if [[ "${STDIN_CFG}" != *'Authorization: Bearer fake-token'* ]]; then
  echo "missing auth header on stdin" >&2
  exit 1
fi
for arg in "$@"; do
  if [[ "${arg}" == *fake-token* ]]; then
    echo "token leaked on argv" >&2
    exit 1
  fi
done
METHOD="GET"
DATA=""
PAGE_TOKEN=""
URL=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) METHOD="$2"; shift 2 ;;
    -d) DATA="$2"; shift 2 ;;
    --data-urlencode) PAGE_TOKEN="$2"; shift 2 ;;
    -K|-H) shift 2 ;;
    -*) shift ;;
    *) URL="$1"; shift ;;
  esac
done
if [ "${METHOD}" = "GET" ]; then
  if [ -z "${PAGE_TOKEN}" ]; then
    cat <<'JSON'
{"volumes":[
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-warm","state":"WARM"},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-hot","state":"HOT","mountPoint":{"ipAddress":"10.1.1.1","mountName":"share_1"}},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-unspec","state":"STATE_UNSPECIFIED","mountPoint":{"ipAddress":"10.1.1.2","mountName":"share_2"}},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-null","mountPoint":{"ipAddress":"10.1.1.3","mountName":"share_3"}}
],"nextPageToken":"page-2"}
JSON
  elif [ "${PAGE_TOKEN}" = "pageToken=page-2" ]; then
    cat <<'JSON'
{"volumes":[
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-unspec-nomp","state":"STATE_UNSPECIFIED"},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-hot-partialmp","state":"HOT","mountPoint":{"ipAddress":"10.1.1.4"}},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-cold","state":"COLD"},
  {"name":"projects/p/locations/l/volumePools/vp/volumes/v-creating","state":"CREATING"}
]}
JSON
  else
    echo "unexpected pageToken: ${PAGE_TOKEN}" >&2
    exit 1
  fi
elif [ "${METHOD}" = "PATCH" ]; then
  printf '%s\t%s\n' "${URL}" "${DATA}" >> "${PATCH_LOG}"
  if [ -n "${FAIL_PATCH_VOL:-}" ] && [[ "${URL}" == *"/${FAIL_PATCH_VOL}?"* ]]; then
    exit 22
  fi
  echo "{}"
else
  echo "unexpected method ${METHOD}" >&2
  exit 1
fi
`
			if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(curlStub), 0755); err != nil {
				t.Fatalf("write curl stub: %v", err)
			}

			patchLog := filepath.Join(tmpDir, "patches.log")
			cmd := exec.Command(shell, scriptFile)
			cmd.Env = append(os.Environ(),
				"PATH="+binDir+":"+os.Getenv("PATH"),
				"PATCH_LOG="+patchLog,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("%s rollback script failed: %v\nstdout:\n%s\nstderr:\n%s", shell, err, stdout.String(), stderr.String())
			}

			rawPatches, err := os.ReadFile(patchLog)
			if err != nil {
				t.Fatalf("read patch log: %v", err)
			}
			gotPatches := map[string]struct {
				url  string
				body map[string]any
			}{}
			for _, line := range strings.Split(strings.TrimSpace(string(rawPatches)), "\n") {
				if line == "" {
					continue
				}
				parts := strings.SplitN(line, "\t", 2)
				if len(parts) != 2 {
					t.Fatalf("malformed patch log line: %q", line)
				}
				var body map[string]any
				if err := json.Unmarshal([]byte(parts[1]), &body); err != nil {
					t.Fatalf("unmarshal patch body %q: %v", parts[1], err)
				}
				volPath := strings.SplitN(parts[0], "?", 2)[0]
				volName := filepath.Base(volPath)
				if _, dup := gotPatches[volName]; dup {
					t.Fatalf("duplicate PATCH call for %s", volName)
				}
				gotPatches[volName] = struct {
					url  string
					body map[string]any
				}{url: parts[0], body: body}
			}

			if len(gotPatches) != 4 {
				t.Fatalf("got %d PATCH calls (%v), want 4 (v-warm, v-hot, v-unspec, v-null)", len(gotPatches), gotPatches)
			}
			checkIpAcls := func(vol string, body map[string]any) {
				t.Helper()
				acls, ok := body["ipAcls"].([]any)
				if !ok || len(acls) != 1 {
					t.Errorf("%s body ipAcls = %#v, want 1 entry", vol, body["ipAcls"])
					return
				}
				entry, ok := acls[0].(map[string]any)
				if !ok {
					t.Errorf("%s body ipAcls[0] = %#v, want object", vol, acls[0])
					return
				}
				gotJSON, _ := json.Marshal(entry)
				wantJSON, _ := json.Marshal(wantACL)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("%s body ipAcls[0] = %s, want %s", vol, gotJSON, wantJSON)
				}
			}
			// v-warm: updateMask=state,ipAcls with state=="HOT" and ipAcls.
			warmPatch, ok := gotPatches["v-warm"]
			if !ok {
				t.Fatalf("missing PATCH for v-warm")
			}
			if !strings.HasSuffix(warmPatch.url, "/v-warm?updateMask=state,ipAcls") {
				t.Errorf("v-warm URL = %q, want suffix /v-warm?updateMask=state,ipAcls", warmPatch.url)
			}
			if warmPatch.body["state"] != "HOT" {
				t.Errorf("v-warm body state = %v, want HOT", warmPatch.body["state"])
			}
			checkIpAcls("v-warm", warmPatch.body)
			// v-hot, v-unspec, v-null: updateMask=ipAcls with ipAcls only (no state).
			for _, name := range []string{"v-hot", "v-unspec", "v-null"} {
				p, ok := gotPatches[name]
				if !ok {
					t.Errorf("missing PATCH for %s", name)
					continue
				}
				if !strings.HasSuffix(p.url, "/"+name+"?updateMask=ipAcls") {
					t.Errorf("%s URL = %q, want suffix /%s?updateMask=ipAcls", name, p.url, name)
				}
				if _, hasState := p.body["state"]; hasState {
					t.Errorf("%s body unexpectedly contains state: %v", name, p.body)
				}
				checkIpAcls(name, p.body)
			}
			// Skipped volumes must not be patched and must emit stderr warnings.
			errOut := stderr.String()
			errLines := strings.Split(errOut, "\n")
			findErrLine := func(vol string) string {
				for _, line := range errLines {
					if strings.Contains(line, vol) {
						return line
					}
				}
				return ""
			}
			for _, skipped := range []struct {
				vol        string
				wantTokens []string
				forbid     string
			}{
				{vol: "v-unspec-nomp", wantTokens: []string{"no complete mountPoint"}},
				{vol: "v-hot-partialmp", wantTokens: []string{"no complete mountPoint"}},
				{vol: "v-cold", wantTokens: []string{"COLD", "unfreeze COLD volumes"}},
				{vol: "v-creating", wantTokens: []string{"CREATING"}, forbid: "unfreeze COLD volumes"},
			} {
				if _, patched := gotPatches[skipped.vol]; patched {
					t.Errorf("volume %s should have been skipped, but was patched", skipped.vol)
				}
				line := findErrLine(skipped.vol)
				if line == "" {
					t.Errorf("stderr missing warning line for %s:\n%s", skipped.vol, errOut)
					continue
				}
				for _, tok := range skipped.wantTokens {
					if !strings.Contains(line, tok) {
						t.Errorf("warning line for %s = %q, want it to contain %q", skipped.vol, line, tok)
					}
				}
				if skipped.forbid != "" && strings.Contains(line, skipped.forbid) {
					t.Errorf("warning line for %s = %q, must not contain %q", skipped.vol, line, skipped.forbid)
				}
			}
			if !strings.Contains(errOut, "skipped 4 volume(s)") {
				t.Errorf("stderr missing skipped summary:\n%s", errOut)
			}

			// Verify a failing PATCH (both on a HOT volume and on a WARM
			// volume) causes non-zero exit while still continuing to process
			// remaining volumes.
			for _, failCase := range []struct {
				vol     string
				wantMsg string
			}{
				{vol: "v-hot", wantMsg: "FAILED to restore the IP ACLs of"},
				{vol: "v-warm", wantMsg: "FAILED to restore state=HOT and IP ACLs of"},
			} {
				failPatchLog := filepath.Join(tmpDir, "patches_fail_"+failCase.vol+".log")
				failCmd := exec.Command(shell, scriptFile)
				failCmd.Env = append(os.Environ(),
					"PATH="+binDir+":"+os.Getenv("PATH"),
					"PATCH_LOG="+failPatchLog,
					"FAIL_PATCH_VOL="+failCase.vol,
				)
				var failErr bytes.Buffer
				failCmd.Stderr = &failErr
				if err := failCmd.Run(); err == nil {
					t.Fatalf("%s rollback script exited 0 despite failed PATCH on %s, want non-zero", shell, failCase.vol)
				}
				if !strings.Contains(failErr.String(), failCase.wantMsg) {
					t.Errorf("stderr missing %q for %s:\n%s", failCase.wantMsg, failCase.vol, failErr.String())
				}
				failRaw, err := os.ReadFile(failPatchLog)
				if err != nil {
					t.Fatalf("read fail patch log for %s: %v", failCase.vol, err)
				}
				if lines := strings.Split(strings.TrimSpace(string(failRaw)), "\n"); len(lines) != 4 {
					t.Errorf("got %d PATCH attempts on partial failure (%s), want 4 (script should continue past one failure)", len(lines), failCase.vol)
				}
			}
		})
	}
}

func extractSectionBashBlock(t *testing.T, md, heading string) string {
	t.Helper()
	var inSec, inCode bool
	var lines []string
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inSec {
			if trimmed == heading {
				inSec = true
			}
			continue
		}
		if !inCode {
			if strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "### ") {
				break
			}
			if trimmed == "```bash" {
				inCode = true
			}
			continue
		}
		if trimmed == "```" {
			break
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

type overlayPatchDoc struct {
	source string
	doc    map[string]any
}

type overlayPatchValue struct {
	source string
	val    any
}

type overlayInspection struct {
	enablesVolumePools bool
	controllerPatches  []overlayPatchDoc
	replicaOverrides   []string
	hpaResources       []string
	controllerJSON6902 []string
	allDocs            []overlayPatchValue
	csiDriverResources []overlayPatchDoc
	csiDriverPatches   []overlayPatchDoc
	csiDriverJSON6902  []overlayPatchValue
}

func inspectOverlay(t *testing.T, rootDir string) overlayInspection {
	t.Helper()
	var out overlayInspection
	visited := map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		clean := filepath.Clean(dir)
		if visited[clean] {
			return
		}
		visited[clean] = true

		kustFile := filepath.Join(clean, "kustomization.yaml")
		kust := readYAMLMap(t, kustFile)

		// Walk inherited resources, bases, and components first so controller
		// patches accumulate in base-to-overlay merge order.
		for _, key := range []string{"resources", "bases", "components"} {
			items, _ := kust[key].([]any)
			for _, item := range items {
				ref, _ := item.(string)
				if ref == "" {
					continue
				}
				resolved := filepath.Join(clean, ref)
				info, err := os.Stat(resolved)
				if err != nil {
					if os.IsNotExist(err) {
						if _, tmplErr := os.Stat(resolved + ".tmpl"); tmplErr == nil {
							resolved += ".tmpl"
							info, err = os.Stat(resolved)
						}
					}
					if err != nil {
						t.Fatalf("%s references missing %s entry %q: %v", kustFile, key, ref, err)
					}
				}
				if info.IsDir() {
					// Recurse into sibling overlays and components, stopping before ../../base.
					if !strings.HasPrefix(ref, "../../base") {
						if _, err := os.Stat(filepath.Join(resolved, "kustomization.yaml")); err == nil {
							walk(resolved)
						}
					}
					continue
				}
				data, err := os.ReadFile(resolved)
				if err != nil {
					t.Fatalf("reading resource %s: %v", resolved, err)
				}
				for _, val := range decodeYAMLValues(t, resolved, data) {
					out.allDocs = append(out.allDocs, overlayPatchValue{source: resolved, val: val})
					doc, ok := val.(map[string]any)
					if !ok {
						continue
					}
					if isControllerHPA(doc) {
						out.hpaResources = append(out.hpaResources, resolved)
					}
					if isCSIDriverDoc(doc, nil) {
						out.csiDriverResources = append(out.csiDriverResources, overlayPatchDoc{source: resolved, doc: doc})
					}
				}
			}
		}

		// Check top-level kustomize replicas: field.
		if replicas, ok := kust["replicas"].([]any); ok {
			for _, item := range replicas {
				rm, _ := item.(map[string]any)
				if rm["name"] == controllerName {
					out.replicaOverrides = append(out.replicaOverrides, kustFile)
				}
			}
		}

		// Inspect patches: and patchesStrategicMerge:.
		for _, key := range []string{"patches", "patchesStrategicMerge"} {
			items, _ := kust[key].([]any)
			for _, item := range items {
				inspectPatchEntry(t, clean, kustFile, item, &out)
			}
		}

		// Inspect patchesJson6902:.
		if jsonPatches, ok := kust["patchesJson6902"].([]any); ok {
			for _, item := range jsonPatches {
				pm, _ := item.(map[string]any)
				target, _ := pm["target"].(map[string]any)
				src, data := loadPatchEntryBytes(t, clean, kustFile, pm)
				vals := decodeYAMLValues(t, src, data)
				for _, val := range vals {
					out.allDocs = append(out.allDocs, overlayPatchValue{source: src, val: val})
				}
				if targetMatchesController(target) {
					out.controllerJSON6902 = append(out.controllerJSON6902, src)
					for _, val := range vals {
						if containsVolumePoolsFlag(val) {
							out.enablesVolumePools = true
						}
					}
				}
				if targetMatchesCSIDriver(target) {
					for _, val := range vals {
						out.csiDriverJSON6902 = append(out.csiDriverJSON6902, overlayPatchValue{source: src, val: val})
					}
				}
			}
		}
	}
	walk(rootDir)
	return out
}

func inspectPatchEntry(t *testing.T, dir, kustFile string, item any, out *overlayInspection) {
	t.Helper()
	var target map[string]any
	var src string
	var data []byte
	switch v := item.(type) {
	case string:
		src, data = readManifestOrTemplate(t, filepath.Join(dir, v))
	case map[string]any:
		target, _ = v["target"].(map[string]any)
		src, data = loadPatchEntryBytes(t, dir, kustFile, v)
	default:
		return
	}
	for _, val := range decodeYAMLValues(t, src, data) {
		out.allDocs = append(out.allDocs, overlayPatchValue{source: src, val: val})
		switch doc := val.(type) {
		case []any:
			if targetMatchesController(target) {
				out.controllerJSON6902 = append(out.controllerJSON6902, src)
				if containsVolumePoolsFlag(doc) {
					out.enablesVolumePools = true
				}
			}
			if targetMatchesCSIDriver(target) {
				out.csiDriverJSON6902 = append(out.csiDriverJSON6902, overlayPatchValue{source: src, val: doc})
			}
		case map[string]any:
			if isControllerDeploymentDoc(doc, target) {
				if enablesVolumePools(doc) {
					out.enablesVolumePools = true
				}
				out.controllerPatches = append(out.controllerPatches, overlayPatchDoc{source: src, doc: doc})
			}
			if isCSIDriverDoc(doc, target) {
				out.csiDriverPatches = append(out.csiDriverPatches, overlayPatchDoc{source: src, doc: doc})
			}
		}
	}
}

func loadPatchEntryBytes(t *testing.T, dir, kustFile string, entry map[string]any) (string, []byte) {
	t.Helper()
	if p, ok := entry["path"].(string); ok && p != "" {
		return readManifestOrTemplate(t, filepath.Join(dir, p))
	}
	if inline, ok := entry["patch"].(string); ok && inline != "" {
		return kustFile + " (inline patch)", []byte(inline)
	}
	return kustFile, nil
}

func readManifestOrTemplate(t *testing.T, path string) (string, []byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && os.IsNotExist(err) {
		if tmplData, tmplErr := os.ReadFile(path + ".tmpl"); tmplErr == nil {
			return path + ".tmpl", tmplData
		}
	}
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return path, data
}

func decodeYAMLValues(t *testing.T, name string, data []byte) []any {
	t.Helper()
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var values []any
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding YAML %s: %v", name, err)
		}
		if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		var val any
		if err := json.Unmarshal(raw, &val); err != nil {
			t.Fatalf("unmarshaling YAML %s: %v", name, err)
		}
		values = append(values, val)
	}
	return values
}

func targetMatchesController(target map[string]any) bool {
	if target == nil {
		return false
	}
	kind, _ := target["kind"].(string)
	if kind != "" && kind != "Deployment" {
		return false
	}
	name, _ := target["name"].(string)
	if name == "" {
		// Match Deployment-wide or selector-only targets fail-closed.
		labelSel, _ := target["labelSelector"].(string)
		annSel, _ := target["annotationSelector"].(string)
		return kind == "Deployment" || labelSel != "" || annSel != ""
	}
	if name == controllerName {
		return true
	}
	// Kustomize target.name supports anchored regexes.
	matched, err := regexp.MatchString("^(?:"+name+")$", controllerName)
	return err == nil && matched
}

func isControllerDeploymentDoc(doc, target map[string]any) bool {
	if targetMatchesController(target) {
		return true
	}
	if doc["kind"] != "Deployment" {
		return false
	}
	meta, _ := doc["metadata"].(map[string]any)
	return meta != nil && meta["name"] == controllerName
}

func targetMatchesCSIDriver(target map[string]any) bool {
	if target == nil {
		return false
	}
	kind, _ := target["kind"].(string)
	if kind != "" && kind != "CSIDriver" {
		return false
	}
	name, _ := target["name"].(string)
	if name == "" {
		labelSel, _ := target["labelSelector"].(string)
		annSel, _ := target["annotationSelector"].(string)
		return kind == "CSIDriver" || labelSel != "" || annSel != ""
	}
	if name == csiDriverName {
		return true
	}
	matched, err := regexp.MatchString("^(?:"+name+")$", csiDriverName)
	return err == nil && matched
}

func isCSIDriverDoc(doc, target map[string]any) bool {
	if targetMatchesCSIDriver(target) {
		return true
	}
	if doc["kind"] != "CSIDriver" {
		return false
	}
	meta, _ := doc["metadata"].(map[string]any)
	return meta == nil || meta["name"] == nil || meta["name"] == csiDriverName
}

func checkCSIDriverJSON6902Patch(t *testing.T, source string, val any) {
	t.Helper()
	ops, ok := val.([]any)
	if !ok {
		return
	}
	for _, rawOp := range ops {
		opMap, ok := rawOp.(map[string]any)
		if !ok {
			continue
		}
		op, _ := opMap["op"].(string)
		path, _ := opMap["path"].(string)
		switch path {
		case "/spec/attachRequired":
			if op == "remove" || opMap["value"] != false {
				t.Errorf("%s modifies CSIDriver /spec/attachRequired (op=%q, value=%v); keep attachRequired: false", source, op, opMap["value"])
			}
		case "/spec":
			specMap, _ := opMap["value"].(map[string]any)
			if op == "remove" || specMap == nil || specMap["attachRequired"] != false {
				t.Errorf("%s modifies CSIDriver /spec without attachRequired: false (op=%q)", source, op)
			}
		case "", "/":
			rootMap, _ := opMap["value"].(map[string]any)
			specMap, _ := rootMap["spec"].(map[string]any)
			if op == "remove" || specMap == nil || specMap["attachRequired"] != false {
				t.Errorf("%s modifies CSIDriver root without spec.attachRequired: false (op=%q)", source, op)
			}
		}
	}
}

func isControllerHPA(doc map[string]any) bool {
	if doc["kind"] != "HorizontalPodAutoscaler" {
		return false
	}
	spec, _ := doc["spec"].(map[string]any)
	ref, _ := spec["scaleTargetRef"].(map[string]any)
	if ref == nil {
		return true
	}
	name, _ := ref["name"].(string)
	return name == "" || name == controllerName
}

func isVolumePoolsFlag(arg string) bool {
	return enablesFlag(arg, "feature-volume-pools")
}

func containsVolumePoolsFlag(v any) bool {
	return containsEnabledFlag(v, "feature-volume-pools")
}

// enablesFlag reports whether arg, a command-line argument, turns the boolean
// flag name on: -name or --name, alone or with a true value.
func enablesFlag(arg, name string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	if flag == name {
		return true
	}
	val, ok := strings.CutPrefix(flag, name+"=")
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(val)
	return err == nil && b
}

// mentionsFlag reports whether arg, a command-line argument, passes the flag
// name with any value (-name, --name, -name=..., or --name=...).
func mentionsFlag(arg, name string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	return flag == name || strings.HasPrefix(flag, name+"=")
}

// containsFlag reports whether a string anywhere in v, a decoded YAML value,
// passes the flag name with any value.
func containsFlag(v any, name string) bool {
	switch x := v.(type) {
	case string:
		return mentionsFlag(x, name)
	case []any:
		for _, elem := range x {
			if containsFlag(elem, name) {
				return true
			}
		}
	case map[string]any:
		for _, elem := range x {
			if containsFlag(elem, name) {
				return true
			}
		}
	}
	return false
}

// containsEnabledFlag reports whether a string anywhere in v, a decoded YAML
// value, turns the boolean flag name on.
func containsEnabledFlag(v any, name string) bool {
	switch x := v.(type) {
	case string:
		return enablesFlag(x, name)
	case []any:
		for _, elem := range x {
			if containsEnabledFlag(elem, name) {
				return true
			}
		}
	case map[string]any:
		for _, elem := range x {
			if containsEnabledFlag(elem, name) {
				return true
			}
		}
	}
	return false
}

func enablesVolumePools(patch map[string]any) bool {
	spec, _ := patch["spec"].(map[string]any)
	tpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tpl["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		if cm["name"] != "gcp-filestore-driver" {
			continue
		}
		args, _ := cm["args"].([]any)
		for _, a := range args {
			s, _ := a.(string)
			if isVolumePoolsFlag(s) {
				return true
			}
		}
	}
	return false
}

func checkOverlayRolloutPatch(t *testing.T, patchFile string, patch map[string]any) {
	t.Helper()
	spec := yamlGetMap(t, patch, "spec")
	// kubectl apply can't switch an existing Deployment to Recreate because
	// kustomize drops rollingUpdate: null while API-defaulted rollingUpdate
	// fields remain. Keep RollingUpdate without a surge pod (note RollingUpdate
	// does not wait for terminating pods to finish exiting), and set the type
	// explicitly, so that the patch states the strategy it relies on.
	strategy := yamlGetMap(t, spec, "strategy")
	if typ := strategy["type"]; typ != "RollingUpdate" {
		t.Errorf("%s: spec.strategy.type = %v, want RollingUpdate", patchFile, typ)
	}
	rollingUpdate := yamlGetMap(t, strategy, "rollingUpdate")
	if got := rollingUpdate["maxSurge"]; got != float64(0) {
		t.Errorf("%s: spec.strategy.rollingUpdate.maxSurge = %v, want 0, so that a rollout does not surge a second controller pod", patchFile, got)
	}
	if got := rollingUpdate["maxUnavailable"]; got != float64(1) {
		t.Errorf("%s: spec.strategy.rollingUpdate.maxUnavailable = %v, want 1, so that a rollout can replace the only controller pod", patchFile, got)
	}
}

func readYAMLMap(t *testing.T, file string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
	}
	vals := decodeYAMLValues(t, file, data)
	if len(vals) == 0 {
		t.Fatalf("parsing %s: empty YAML document", file)
	}
	m, ok := vals[0].(map[string]any)
	if !ok {
		t.Fatalf("parsing %s: got %T, want map", file, vals[0])
	}
	return m
}

func yamlGet(t *testing.T, o any, keys ...any) any {
	t.Helper()
	cur := o
	for i, k := range keys {
		switch k := k.(type) {
		case string:
			m, ok := cur.(map[string]any)
			if !ok {
				t.Fatalf("path %v: element %d is %T, want map", keys, i, cur)
			}
			v, ok := m[k]
			if !ok {
				t.Fatalf("path %v: key %q not found", keys, k)
			}
			cur = v
		case int:
			l, ok := cur.([]any)
			if !ok || k < 0 || k >= len(l) {
				t.Fatalf("path %v: element %d is %T (len %d), want list with index %d", keys, i, cur, len(l), k)
			}
			cur = l[k]
		default:
			t.Fatalf("path %v: unsupported key type %T", keys, k)
		}
	}
	return cur
}

func yamlGetMap(t *testing.T, o any, keys ...any) map[string]any {
	t.Helper()
	v := yamlGet(t, o, keys...)
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("path %v: got %T, want map", keys, v)
	}
	return m
}
