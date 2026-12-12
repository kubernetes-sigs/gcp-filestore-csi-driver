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
	controllerName     = "gcp-filestore-csi-controller"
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

type overlayPatchDoc struct {
	source string
	doc    map[string]any
}

type overlayInspection struct {
	enablesVolumePools bool
	controllerPatches  []overlayPatchDoc
	replicaOverrides   []string
	hpaResources       []string
	controllerJSON6902 []string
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
					doc, ok := val.(map[string]any)
					if !ok {
						continue
					}
					if isControllerHPA(doc) {
						out.hpaResources = append(out.hpaResources, resolved)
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
				if !targetMatchesController(target) {
					continue
				}
				src, data := loadPatchEntryBytes(t, clean, kustFile, pm)
				out.controllerJSON6902 = append(out.controllerJSON6902, src)
				for _, val := range decodeYAMLValues(t, src, data) {
					if containsVolumePoolsFlag(val) {
						out.enablesVolumePools = true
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
		switch doc := val.(type) {
		case []any:
			if targetMatchesController(target) {
				out.controllerJSON6902 = append(out.controllerJSON6902, src)
				if containsVolumePoolsFlag(doc) {
					out.enablesVolumePools = true
				}
			}
		case map[string]any:
			if !isControllerDeploymentDoc(doc, target) {
				continue
			}
			if enablesVolumePools(doc) {
				out.enablesVolumePools = true
			}
			out.controllerPatches = append(out.controllerPatches, overlayPatchDoc{source: src, doc: doc})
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
	flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	if flag == "feature-volume-pools" {
		return true
	}
	val, ok := strings.CutPrefix(flag, "feature-volume-pools=")
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(val)
	return err == nil && b
}

func containsVolumePoolsFlag(v any) bool {
	switch x := v.(type) {
	case string:
		return isVolumePoolsFlag(x)
	case []any:
		for _, elem := range x {
			if containsVolumePoolsFlag(elem) {
				return true
			}
		}
	case map[string]any:
		for _, elem := range x {
			if containsVolumePoolsFlag(elem) {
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
