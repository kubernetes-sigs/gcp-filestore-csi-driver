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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/google/go-cmp/cmp"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	baseControllerFile   = "../../base/controller/controller.yaml"
	baseNodeFile         = "../../base/node_linux/node.yaml"
	baseSetupClusterFile = "../../base/controller/setup_cluster.yaml"
	baseCSIDriverFile    = "../../base/controller/csi_driver.yaml"
	controllerName       = "gcp-filestore-csi-controller"
	provisionerRoleName  = "gcp-filestore-csi-provisioner-role"
	csiDriverName        = "filestore.csi.storage.gke.io"
)

// TestControllerRunsOnePod checks base replicas: 1 and core/nodes read-only
// RBAC, verifies every overlay enabling --feature-volume-pools=true configures
// RollingUpdate (maxSurge: 0, maxUnavailable: 1) without replica overrides or
// HPAs, and validates rendered kustomize output when kustomize/kubectl exists.
func TestControllerRunsOnePod(t *testing.T) {
	if got := get(t, readYAML(t, baseControllerFile), "spec", "replicas"); got != float64(1) {
		t.Errorf("%s: spec.replicas = %v, want 1", baseControllerFile, got)
	}
	checkCoreNodesRule(t, baseSetupClusterFile, readBaseProvisionerRoleRules(t))

	checked := map[string]bool{}
	for _, kustFile := range mustGlob(t, "../*/kustomization.yaml") {
		dir := filepath.Dir(kustFile)
		if !slices.ContainsFunc(mustGlob(t, filepath.Join(dir, "*.yaml")), func(f string) bool {
			return slices.ContainsFunc(findStrings(decodeYAMLFile(t, f), "feature-volume-pools"), isVolumePoolsFlag)
		}) {
			continue
		}
		overlay := filepath.Base(dir)
		checked[overlay] = true
		t.Run(overlay, func(t *testing.T) {
			kust := readYAML(t, kustFile)
			for _, r := range sliceVal(kust["replicas"]) {
				if m, _ := r.(obj); m["name"] == controllerName {
					t.Errorf("%s overrides replicas for %s", kustFile, controllerName)
				}
			}
			if !kustomizationRefsPatchPath(kust, "controller_patch.yaml") {
				t.Errorf("%s does not actively reference controller_patch.yaml in patches or patchesStrategicMerge", kustFile)
			}
			patchFile := filepath.Join(dir, "controller_patch.yaml")
			patch := readYAML(t, patchFile)
			checkRolloutStrategy(t, patchFile, patch)
			for _, f := range mustGlob(t, filepath.Join(dir, "*.yaml")) {
				docs := decodeYAMLFile(t, f)
				for _, doc := range docs {
					if m, _ := doc.(obj); m["kind"] == "HorizontalPodAutoscaler" {
						t.Errorf("%s defines a HorizontalPodAutoscaler in overlay %s", f, overlay)
					}
				}
				for _, msg := range checkControllerReplicasOverrides(t, f, docs) {
					t.Error(msg)
				}
			}
		})
	}
	for _, req := range []string{"substrate", "volumepool"} {
		if !checked[req] {
			t.Errorf("expected overlay %q to be audited for --feature-volume-pools rollout policy", req)
		}
	}
	t.Run("kustomize_build", runKustomizeBuildChecks)
}

// TestProvisionerVolumeAttachmentsRBAC checks that base does not grant
// volumeattachments, substrate and volumepool append read-only get/list/watch
// on storage.k8s.io/volumeattachments to gcp-filestore-csi-provisioner-role,
// and no other overlay grants volumeattachments (or write verbs).
func TestProvisionerVolumeAttachmentsRBAC(t *testing.T) {
	baseRules := readBaseProvisionerRoleRules(t)
	checkCoreNodesRule(t, baseSetupClusterFile, baseRules)
	for _, raw := range baseRules {
		if rm, _ := raw.(obj); slices.Contains(strSlice(rm["resources"]), "volumeattachments") {
			t.Errorf("%s: base ClusterRole %q must not grant volumeattachments", baseSetupClusterFile, provisionerRoleName)
		}
	}
	for _, overlay := range []string{"substrate", "volumepool"} {
		t.Run(overlay, func(t *testing.T) {
			dir := filepath.Join("..", overlay)
			kustFile := filepath.Join(dir, "kustomization.yaml")
			kust := readYAML(t, kustFile)
			hasRBACPatch := false
			for _, raw := range sliceVal(kust["patches"]) {
				p, _ := raw.(obj)
				target, _ := p["target"].(obj)
				if cleanPatchPath(p["path"]) == "rbac_patch.yaml" &&
					target["kind"] == "ClusterRole" &&
					target["name"] == provisionerRoleName {
					hasRBACPatch = true
					break
				}
			}
			if !hasRBACPatch {
				t.Errorf("%s missing active patches entry with path rbac_patch.yaml targeting ClusterRole/%s", kustFile, provisionerRoleName)
			}
			patchFile := filepath.Join(dir, "rbac_patch.yaml")
			found := false
			for _, val := range decodeYAMLFile(t, patchFile) {
				for _, raw := range sliceVal(val) {
					op, _ := raw.(obj)
					if op["op"] != "add" || op["path"] != "/rules/-" {
						t.Errorf("%s: unexpected JSON6902 op=%v path=%v; use op:add /rules/-", patchFile, op["op"], op["path"])
						continue
					}
					if rule, _ := op["value"].(obj); slices.Contains(strSlice(rule["resources"]), "volumeattachments") {
						found = true
						checkVolumeAttachmentsRule(t, patchFile, rule)
					}
				}
			}
			if !found {
				t.Errorf("%s missing read-only storage.k8s.io/volumeattachments rule", patchFile)
			}
		})
	}
	for _, f := range mustGlob(t, "../*/*.yaml") {
		if overlay := filepath.Base(filepath.Dir(f)); overlay == "substrate" || overlay == "volumepool" {
			continue
		}
		if strings.Contains(strings.ToLower(string(mustReadFile(t, f))), "volumeattachments") {
			t.Errorf("non-VolumePool overlay file %s unexpectedly mentions volumeattachments", f)
		}
	}
}

// TestCSIDriverAttachRequiredFalse checks that base CSIDriver sets
// attachRequired: false and no overlay sets attachRequired: true, removes it,
// or replaces /spec or root without preserving attachRequired: false.
func TestCSIDriverAttachRequiredFalse(t *testing.T) {
	if got := get(t, readYAML(t, baseCSIDriverFile), "spec", "attachRequired"); got != false {
		t.Errorf("%s: spec.attachRequired = %v, want false", baseCSIDriverFile, got)
	}
	for _, f := range mustGlob(t, "../*/*.yaml") {
		for _, msg := range checkAttachRequiredDocs(t, f, decodeYAMLFile(t, f)) {
			t.Error(msg)
		}
	}
	t.Run("static_guard_catches_whole_object_and_copy_move_patches", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			yaml    string
			wantErr bool
		}{
			{
				name:    "replace /spec dropping attachRequired",
				yaml:    "- op: replace\n  path: /spec\n  value:\n    fsGroupPolicy: File\n",
				wantErr: true,
			},
			{
				name:    "replace /spec preserving attachRequired false",
				yaml:    "- op: replace\n  path: /spec\n  value:\n    attachRequired: false\n    fsGroupPolicy: File\n",
				wantErr: false,
			},
			{
				name:    "replace root / dropping attachRequired",
				yaml:    "- op: replace\n  path: /\n  value:\n    spec:\n      fsGroupPolicy: File\n",
				wantErr: true,
			},
			{
				name:    "replace empty root path dropping attachRequired",
				yaml:    "- op: replace\n  path: \"\"\n  value:\n    spec:\n      fsGroupPolicy: File\n",
				wantErr: true,
			},
			{
				name:    "copy targeting /spec/attachRequired",
				yaml:    "- op: copy\n  from: /spec/other\n  path: /spec/attachRequired\n",
				wantErr: true,
			},
			{
				name:    "move targeting /spec/attachRequired",
				yaml:    "- op: move\n  from: /spec/other\n  path: /spec/attachRequired\n",
				wantErr: true,
			},
			{
				name:    "inline kustomization patch replacing /spec",
				yaml:    "kind: Kustomization\npatches:\n- target:\n    kind: CSIDriver\n  patch: |-\n    - op: replace\n      path: /spec\n      value:\n        fsGroupPolicy: File\n",
				wantErr: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				errs := checkAttachRequiredDocs(t, "kustomization.yaml", decodeYAML(t, tc.name, []byte(tc.yaml)))
				if tc.wantErr && len(errs) == 0 {
					t.Errorf("expected static guard error for %s, got none", tc.name)
				}
				if !tc.wantErr && len(errs) > 0 {
					t.Errorf("unexpected static guard error for %s: %v", tc.name, errs)
				}
			})
		}
	})
}

// TestVolumePoolOverlaysLeaveWarmOff checks that neither base controller/node
// manifests nor any overlay YAML (including multi-line inline patch strings)
// mentions --feature-volume-pool-warm (not even =false, which fails startup on
// older pinned images).
func TestVolumePoolOverlaysLeaveWarmOff(t *testing.T) {
	for _, f := range append([]string{baseControllerFile, baseNodeFile}, mustGlob(t, "../*/*.yaml")...) {
		if slices.ContainsFunc(findStrings(decodeYAMLFile(t, f), "feature-volume-pool-warm"), func(arg string) bool {
			return stringMentionsFlag(arg, "feature-volume-pool-warm")
		}) {
			t.Errorf("%s mentions --feature-volume-pool-warm, which breaks overlays pinned to images predating the flag", f)
		}
	}
	t.Run("static_guard_catches_multiline_and_inline_patches", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			yaml string
			want bool
		}{
			{
				name: "multiline YAML inline patch",
				yaml: "kind: Kustomization\npatches:\n- patch: |-\n    apiVersion: apps/v1\n    kind: Deployment\n    spec:\n      template:\n        spec:\n          containers:\n          - name: gcp-filestore-driver\n            args:\n            - --feature-volume-pool-warm=true\n",
				want: true,
			},
			{
				name: "inline YAML flow array with quotes",
				yaml: "kind: Kustomization\npatches:\n- patch: |-\n    args: [\"--feature-volume-pool-warm=false\", \"--v=5\"]\n",
				want: true,
			},
			{
				name: "compact JSON6902 inline patch",
				yaml: "kind: Kustomization\npatches:\n- patch: '[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--feature-volume-pool-warm=true\"}]'\n",
				want: true,
			},
			{
				name: "single-dash flag in inline patch",
				yaml: "kind: Kustomization\npatches:\n- patch: 'args: [-feature-volume-pool-warm]'\n",
				want: true,
			},
			{
				name: "plain prose without leading dash",
				yaml: "note: enable feature-volume-pool-warm only after upgrading nodes\n",
				want: false,
			},
			{
				name: "different flag name prefix",
				yaml: "args: ['--feature-volume-pool-warm-extra=true']\n",
				want: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := slices.ContainsFunc(findStrings(decodeYAML(t, tc.name, []byte(tc.yaml)), "feature-volume-pool-warm"), func(arg string) bool {
					return stringMentionsFlag(arg, "feature-volume-pool-warm")
				})
				if got != tc.want {
					t.Errorf("stringMentionsFlag(%s) = %v, want %v", tc.name, got, tc.want)
				}
			})
		}
	})
}

func runKustomizeBuildChecks(t *testing.T) {
	t.Helper()
	bin, err := exec.LookPath("kustomize")
	buildArgs := []string{"build"}
	if err != nil {
		if bin, err = exec.LookPath("kubectl"); err != nil {
			t.Skip("kustomize (and kubectl) not found on PATH")
		}
		buildArgs = []string{"kustomize"}
	}
	tmpRoot := t.TempDir()
	k8sSrc, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve deploy/kubernetes: %v", err)
	}
	if err := os.CopyFS(tmpRoot, os.DirFS(k8sSrc)); err != nil {
		t.Fatalf("copy deploy/kubernetes: %v", err)
	}
	saPatch := filepath.Join(tmpRoot, "overlays", "substrate", "serviceaccount_patch.yaml")
	if _, err := os.Stat(saPatch); os.IsNotExist(err) {
		rendered := strings.ReplaceAll(string(mustReadFile(t, saPatch+".tmpl")), "${GCP_SERVICE_ACCOUNT}", "test-sa@test-project.iam.gserviceaccount.com")
		if err := os.WriteFile(saPatch, []byte(rendered), 0644); err != nil {
			t.Fatalf("write rendered serviceaccount_patch.yaml: %v", err)
		}
	}
	render := func(t *testing.T, overlay string) []any {
		t.Helper()
		cmd := exec.Command(bin, append(slices.Clone(buildArgs), filepath.Join(tmpRoot, "overlays", overlay))...)
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("%s %v failed: %v\nstderr:\n%s", bin, cmd.Args, err, ee.Stderr)
			}
			t.Fatalf("%s %v failed: %v", bin, cmd.Args, err)
		}
		return decodeYAML(t, overlay, out)
	}

	baseRules := readBaseProvisionerRoleRules(t)
	checkNoWarmFlag := func(t *testing.T, overlay string, docs []any) {
		t.Helper()
		if slices.ContainsFunc(findStrings(docs, "feature-volume-pool-warm"), func(arg string) bool {
			return stringMentionsFlag(arg, "feature-volume-pool-warm")
		}) {
			t.Errorf("%s rendered manifests mention --feature-volume-pool-warm", overlay)
		}
	}

	t.Run("stable-master_omits_volumeattachments", func(t *testing.T) {
		docs := render(t, "stable-master")
		checkNoWarmFlag(t, "stable-master", docs)
		rules := getList(t, findDoc(t, docs, "ClusterRole", provisionerRoleName), "rules")
		if diff := cmp.Diff(baseRules, rules); diff != "" {
			t.Errorf("stable-master ClusterRole rules mismatch (-base +rendered):\n%s", diff)
		}
		checkCoreNodesRule(t, "stable-master", rules)
		if got := get(t, findDoc(t, docs, "CSIDriver", csiDriverName), "spec", "attachRequired"); got != false {
			t.Errorf("stable-master CSIDriver attachRequired = %v, want false", got)
		}
	})
	for _, overlay := range []string{"volumepool", "substrate"} {
		t.Run(overlay, func(t *testing.T) {
			docs := render(t, overlay)
			checkNoWarmFlag(t, overlay, docs)
			deploy := findDoc(t, docs, "Deployment", controllerName)
			if got := get(t, deploy, "spec", "replicas"); got != float64(1) {
				t.Errorf("%s Deployment replicas = %v, want 1", overlay, got)
			}
			checkRolloutStrategy(t, overlay, deploy)
			rules := getList(t, findDoc(t, docs, "ClusterRole", provisionerRoleName), "rules")
			if len(rules) != len(baseRules)+1 {
				t.Fatalf("%s ClusterRole has %d rules, want %d", overlay, len(rules), len(baseRules)+1)
			}
			if diff := cmp.Diff(baseRules, rules[:len(baseRules)]); diff != "" {
				t.Errorf("%s ClusterRole altered base rules (-base +rendered):\n%s", overlay, diff)
			}
			checkCoreNodesRule(t, overlay, rules)
			added, _ := rules[len(baseRules)].(obj)
			checkVolumeAttachmentsRule(t, overlay, added)
			if got := get(t, findDoc(t, docs, "CSIDriver", csiDriverName), "spec", "attachRequired"); got != false {
				t.Errorf("%s CSIDriver attachRequired = %v, want false", overlay, got)
			}
		})
	}
}

func readBaseProvisionerRoleRules(t *testing.T) []any {
	t.Helper()
	return getList(t, findDoc(t, decodeYAMLFile(t, baseSetupClusterFile), "ClusterRole", provisionerRoleName), "rules")
}

func findDoc(t *testing.T, docs []any, kind, name string) obj {
	t.Helper()
	for _, v := range docs {
		if doc, _ := v.(obj); doc["kind"] == kind {
			if meta, _ := doc["metadata"].(obj); meta["name"] == name {
				return doc
			}
		}
	}
	t.Fatalf("%s/%s not found", kind, name)
	return nil
}

func checkCoreNodesRule(t *testing.T, src string, rules []any) {
	t.Helper()
	found := false
	for _, raw := range rules {
		rm, _ := raw.(obj)
		groups, resources, verbs := strSlice(rm["apiGroups"]), strSlice(rm["resources"]), strSlice(rm["verbs"])
		if slices.Contains(groups, "*") || slices.Contains(resources, "*") || slices.Contains(verbs, "*") {
			t.Errorf("%s: ClusterRole has wildcard rule %+v", src, rm)
		}
		if !slices.Contains(groups, "") {
			continue
		}
		for _, r := range resources {
			if strings.HasPrefix(r, "nodes/") {
				t.Errorf("%s: ClusterRole grants unexpected subresource %s", src, r)
			}
		}
		if slices.Contains(resources, "nodes") {
			found = true
			slices.Sort(verbs)
			if diff := cmp.Diff([]string{"get", "list", "watch"}, verbs); diff != "" {
				t.Errorf("%s: core/nodes verbs mismatch (-want +got):\n%s", src, diff)
			}
		}
	}
	if !found {
		t.Errorf("%s: ClusterRole missing core/nodes get/list/watch rule", src)
	}
}

func checkVolumeAttachmentsRule(t *testing.T, src string, rule obj) {
	t.Helper()
	verbs := strSlice(rule["verbs"])
	slices.Sort(verbs)
	want := map[string][]string{"apiGroups": {"storage.k8s.io"}, "resources": {"volumeattachments"}, "verbs": {"get", "list", "watch"}}
	got := map[string][]string{"apiGroups": strSlice(rule["apiGroups"]), "resources": strSlice(rule["resources"]), "verbs": verbs}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("%s: volumeattachments rule mismatch (-want +got):\n%s", src, diff)
	}
}

func checkRolloutStrategy(t *testing.T, src string, doc obj) {
	t.Helper()
	strategy := getObj(t, doc, "spec", "strategy")
	ru := getObj(t, strategy, "rollingUpdate")
	if strategy["type"] != "RollingUpdate" || ru["maxSurge"] != float64(0) || ru["maxUnavailable"] != float64(1) {
		t.Errorf("%s: strategy = %v, want RollingUpdate (maxSurge=0, maxUnavailable=1)", src, strategy)
	}
}

func cleanPatchPath(v any) string {
	s, ok := v.(string)
	if !ok || s == "" {
		return ""
	}
	return filepath.Clean(s)
}

func kustomizationRefsPatchPath(kust obj, wantPath string) bool {
	for _, raw := range sliceVal(kust["patches"]) {
		if p, _ := raw.(obj); cleanPatchPath(p["path"]) == wantPath {
			return true
		}
	}
	for _, s := range strSlice(kust["patchesStrategicMerge"]) {
		if cleanPatchPath(s) == wantPath {
			return true
		}
	}
	return false
}

func checkControllerReplicasOverrides(t *testing.T, src string, docs []any) []string {
	t.Helper()
	var errs []string
	var walk func(curSrc string, isControllerTarget bool, v any)
	walk = func(curSrc string, isControllerTarget bool, v any) {
		switch x := v.(type) {
		case obj:
			meta, _ := x["metadata"].(obj)
			matchesController := isControllerTarget || meta["name"] == controllerName || filepath.Base(curSrc) == "controller_patch.yaml"
			if spec, _ := x["spec"].(obj); spec != nil && spec["replicas"] != nil && matchesController {
				errs = append(errs, fmt.Sprintf("%s sets spec.replicas = %v for %s; keep base replicas: 1", curSrc, spec["replicas"], controllerName))
			}
			if op, hasOp := x["op"].(string); hasOp {
				if p, hasPath := x["path"].(string); hasPath {
					if p == "/spec/replicas" {
						errs = append(errs, fmt.Sprintf("%s modifies /spec/replicas (op=%q, value=%v); keep base replicas: 1", curSrc, op, x["value"]))
					} else if p == "/spec" {
						if val, _ := x["value"].(obj); val != nil && val["replicas"] != nil {
							errs = append(errs, fmt.Sprintf("%s modifies /spec with replicas = %v; keep base replicas: 1", curSrc, val["replicas"]))
						}
					} else if p == "/" || p == "" {
						if val, _ := x["value"].(obj); val != nil {
							if spec, _ := val["spec"].(obj); spec != nil && spec["replicas"] != nil {
								errs = append(errs, fmt.Sprintf("%s modifies root path %q with spec.replicas = %v; keep base replicas: 1", curSrc, p, spec["replicas"]))
							}
						}
					}
				}
			}
			for _, field := range []string{"patches", "patchesJson6902"} {
				for _, raw := range sliceVal(x[field]) {
					p, _ := raw.(obj)
					patchStr, ok := p["patch"].(string)
					if !ok || strings.TrimSpace(patchStr) == "" {
						continue
					}
					target, _ := p["target"].(obj)
					targetIsCtrl := target == nil || target["name"] == controllerName || (target["kind"] == "Deployment" && target["name"] == nil)
					walk(curSrc+" (inline patch)", targetIsCtrl, decodeYAML(t, curSrc+" (inline patch)", []byte(patchStr)))
				}
			}
		case []any:
			for _, elem := range x {
				walk(curSrc, isControllerTarget, elem)
			}
		}
	}
	walk(src, false, docs)
	return errs
}

func checkAttachRequiredDocs(t *testing.T, src string, docs []any) []string {
	t.Helper()
	var errs []string
	var walk func(curSrc string, v any)
	walk = func(curSrc string, v any) {
		switch x := v.(type) {
		case obj:
			if val, ok := x["attachRequired"]; ok && val != false {
				errs = append(errs, fmt.Sprintf("%s sets attachRequired = %v, want false", curSrc, val))
			}
			if op, hasOp := x["op"].(string); hasOp {
				if p, hasPath := x["path"].(string); hasPath {
					switch p {
					case "/spec/attachRequired":
						if op == "remove" || op == "copy" || op == "move" || x["value"] != false {
							errs = append(errs, fmt.Sprintf("%s modifies /spec/attachRequired (op=%q, value=%v)", curSrc, op, x["value"]))
						}
					case "/spec":
						val, _ := x["value"].(obj)
						if op == "remove" || op == "copy" || op == "move" || val == nil || val["attachRequired"] != false {
							errs = append(errs, fmt.Sprintf("%s modifies /spec without preserving attachRequired: false (op=%q, value=%v)", curSrc, op, x["value"]))
						}
					case "/", "":
						val, _ := x["value"].(obj)
						spec, _ := val["spec"].(obj)
						if op == "remove" || op == "copy" || op == "move" || spec == nil || spec["attachRequired"] != false {
							errs = append(errs, fmt.Sprintf("%s modifies root path %q without preserving spec.attachRequired: false (op=%q, value=%v)", curSrc, p, op, x["value"]))
						}
					}
				}
				if op == "move" {
					if from, _ := x["from"].(string); from == "/spec/attachRequired" || from == "/spec" || from == "/" || from == "" {
						errs = append(errs, fmt.Sprintf("%s moves from %q, removing attachRequired", curSrc, from))
					}
				}
			}
			for _, field := range []string{"patches", "patchesJson6902"} {
				for _, raw := range sliceVal(x[field]) {
					if p, _ := raw.(obj); p != nil {
						if patchStr, ok := p["patch"].(string); ok && strings.TrimSpace(patchStr) != "" {
							walk(curSrc+" (inline patch)", decodeYAML(t, curSrc+" (inline patch)", []byte(patchStr)))
						}
					}
				}
			}
			for _, elem := range x {
				walk(curSrc, elem)
			}
		case []any:
			for _, elem := range x {
				walk(curSrc, elem)
			}
		}
	}
	walk(src, docs)
	return errs
}

func isVolumePoolsFlag(arg string) bool {
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	if flag == "feature-volume-pools" {
		return true
	}
	val, ok := strings.CutPrefix(flag, "feature-volume-pools=")
	b, err := strconv.ParseBool(val)
	return ok && err == nil && b
}

func mentionsFlag(arg, name string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	return flag == name || strings.HasPrefix(flag, name+"=")
}

func stringMentionsFlag(s, name string) bool {
	if mentionsFlag(s, name) {
		return true
	}
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`[]{},;"'`, r)
	}) {
		if mentionsFlag(tok, name) {
			return true
		}
	}
	return false
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	files, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	return files
}

func mustReadFile(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
	}
	return b
}

func sliceVal(v any) []any { s, _ := v.([]any); return s }

func strSlice(v any) []string {
	var out []string
	for _, e := range sliceVal(v) {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func decodeYAMLFile(t *testing.T, file string) []any {
	t.Helper()
	return decodeYAML(t, file, mustReadFile(t, file))
}

func decodeYAML(t *testing.T, name string, data []byte) []any {
	t.Helper()
	var values []any
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding YAML %s: %v", name, err)
		}
		if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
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

type obj = map[string]any

func readYAML(t *testing.T, file string) obj {
	t.Helper()
	docs := decodeYAMLFile(t, file)
	if len(docs) == 0 {
		t.Fatalf("%s: empty YAML document", file)
	}
	m, ok := docs[0].(obj)
	if !ok {
		t.Fatalf("%s: expected YAML mapping, got %T", file, docs[0])
	}
	return m
}

func get(t *testing.T, o any, keys ...any) any {
	t.Helper()
	cur := o
	for i, k := range keys {
		switch k := k.(type) {
		case string:
			m, ok := cur.(obj)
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

func getList(t *testing.T, o any, keys ...any) []any {
	t.Helper()
	v := get(t, o, keys...)
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("path %v: got %T, want list", keys, v)
	}
	return l
}

func getObj(t *testing.T, o any, keys ...any) obj {
	t.Helper()
	v := get(t, o, keys...)
	m, ok := v.(obj)
	if !ok {
		t.Fatalf("path %v: got %T, want map", keys, v)
	}
	return m
}

func findStrings(o any, substr string) []string {
	var found []string
	switch o := o.(type) {
	case string:
		if strings.Contains(o, substr) {
			found = append(found, o)
		}
	case obj:
		for _, v := range o {
			found = append(found, findStrings(v, substr)...)
		}
	case []any:
		for _, v := range o {
			found = append(found, findStrings(v, substr)...)
		}
	}
	return found
}
