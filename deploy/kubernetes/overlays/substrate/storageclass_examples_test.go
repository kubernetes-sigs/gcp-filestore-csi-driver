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
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/yaml"
)

// The NFS mount options that the Substrate StorageClass templates and the
// Volume Pool StorageClass examples set. README.md explains them.
var (
	// multiNodeMountOptions are for volumes that several nodes may mount at
	// once.
	multiNodeMountOptions = []string{"vers=3", "proto=tcp", "mountproto=tcp", "port=2049", "mountport=2050", "nconnect=8", "rsize=524288", "wsize=524288"}
	// singleNodeMountOptions add nolock and actimeo=60, for volumes that one
	// node mounts at a time.
	singleNodeMountOptions = []string{"vers=3", "proto=tcp", "mountproto=tcp", "port=2049", "mountport=2050", "nolock", "nconnect=8", "rsize=524288", "wsize=524288", "actimeo=60"}
	// sharedSubstrateMountOptions add only nolock, for gVisor actors that
	// share a volume.
	sharedSubstrateMountOptions = []string{"vers=3", "proto=tcp", "mountproto=tcp", "port=2049", "mountport=2050", "nolock", "nconnect=8", "rsize=524288", "wsize=524288"}
)

const examplesDir = "../../../../examples/kubernetes"

func readExample(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(examplesDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// renderSubstrateTemplate replaces the placeholders of a Substrate
// StorageClass template, as deploy.sh does, and parses the result.
func renderSubstrateTemplate(t *testing.T, rel string) storagev1.StorageClass {
	t.Helper()
	rendered := strings.NewReplacer(
		"<PROJECT_ID>", "demo-project",
		"<LOCATION>", "us-central1",
		"<VOLUMEPOOL_NAME>", "demo-pool",
		"<STORAGECLASS_NAME>", "demo-sc",
	).Replace(readExample(t, rel))
	if left := regexp.MustCompile(`(?m)^[^#\n]*<[A-Z_]+>`).FindString(rendered); left != "" {
		t.Fatalf("%s has a placeholder that isn't replaced: %q", rel, left)
	}
	var sc storagev1.StorageClass
	if err := yaml.UnmarshalStrict([]byte(rendered), &sc); err != nil {
		t.Fatalf("failed to parse %s: %v", rel, err)
	}
	return sc
}

func parseExample(t *testing.T, rel string, obj any) {
	t.Helper()
	if err := yaml.UnmarshalStrict([]byte(readExample(t, rel)), obj); err != nil {
		t.Fatalf("failed to parse %s: %v", rel, err)
	}
}

// checkSameClassSettings checks that got, from the file gotFile, has the
// provisioner, reclaimPolicy, volumeBindingMode, allowVolumeExpansion and
// parameters (other than mount-options) of want, from wantFile, so that the
// classes differ only in their mount options.
func checkSameClassSettings(t *testing.T, wantFile string, want storagev1.StorageClass, gotFile string, got storagev1.StorageClass) {
	t.Helper()
	params := func(sc storagev1.StorageClass) map[string]string {
		p := maps.Clone(sc.Parameters)
		delete(p, "mount-options")
		return p
	}
	if got.Provisioner != want.Provisioner || !maps.Equal(params(got), params(want)) ||
		!equalPtr(got.ReclaimPolicy, want.ReclaimPolicy) || !equalPtr(got.VolumeBindingMode, want.VolumeBindingMode) ||
		!equalPtr(got.AllowVolumeExpansion, want.AllowVolumeExpansion) {
		t.Errorf("%s differs from %s beyond the mount options:\n%s: provisioner %q, parameters %v, reclaimPolicy %v, volumeBindingMode %v, allowVolumeExpansion %v\n%s: provisioner %q, parameters %v, reclaimPolicy %v, volumeBindingMode %v, allowVolumeExpansion %v",
			gotFile, wantFile,
			gotFile, got.Provisioner, params(got), deref(got.ReclaimPolicy), deref(got.VolumeBindingMode), deref(got.AllowVolumeExpansion),
			wantFile, want.Provisioner, params(want), deref(want.ReclaimPolicy), deref(want.VolumeBindingMode), deref(want.AllowVolumeExpansion))
	}
}

// deref returns *p, or the zero value if p is nil, for error messages.
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func equalPtr[T comparable](a, b *T) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func TestSubstrateStorageClassTemplates(t *testing.T) {
	const singleFile, sharedFile = "substrate/storageclass.yaml.tmpl", "substrate/storageclass-shared.yaml.tmpl"
	single := renderSubstrateTemplate(t, singleFile)
	shared := renderSubstrateTemplate(t, sharedFile)
	for _, tc := range []struct {
		name string
		sc   storagev1.StorageClass
		want []string
	}{
		{name: "single-actor template", sc: single, want: singleNodeMountOptions},
		{name: "shared template", sc: shared, want: sharedSubstrateMountOptions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Agent Substrate ignores mountOptions.
			if len(tc.sc.MountOptions) != 0 {
				t.Errorf("mountOptions = %v, want none: Agent Substrate reads only parameters", tc.sc.MountOptions)
			}
			if got := tc.sc.Parameters["mount-options"]; got != strings.Join(tc.want, ",") {
				t.Errorf("parameters.mount-options = %q, want %q", got, strings.Join(tc.want, ","))
			}
		})
	}
	t.Run("shared template differs only in its mount options", func(t *testing.T) {
		checkSameClassSettings(t, singleFile, single, sharedFile, shared)
	})
}

func TestVolumePoolStorageClassExamples(t *testing.T) {
	const multiFile, singleFile = "volumepool/storageclass.yaml", "volumepool/storageclass-single-node.yaml"
	var multi, single storagev1.StorageClass
	parseExample(t, multiFile, &multi)
	parseExample(t, singleFile, &single)

	for _, tc := range []struct {
		file string
		sc   storagev1.StorageClass
		want []string
	}{
		{file: multiFile, sc: multi, want: multiNodeMountOptions},
		{file: singleFile, sc: single, want: singleNodeMountOptions},
	} {
		t.Run(tc.file, func(t *testing.T) {
			if !slices.Equal(tc.sc.MountOptions, tc.want) {
				t.Errorf("mountOptions = %v, want %v", tc.sc.MountOptions, tc.want)
			}
			// The examples are for Kubernetes PVCs, which take mountOptions.
			if _, ok := tc.sc.Parameters["mount-options"]; ok {
				t.Errorf("parameters.mount-options is set; the example sets mountOptions")
			}
		})
	}
	t.Run("single-node example differs only in its mount options", func(t *testing.T) {
		checkSameClassSettings(t, multiFile, multi, singleFile, single)
	})
	// nolock and actimeo=60 are safe only if one Pod uses the volume at a
	// time, so the single-node class comes with a ReadWriteOncePod PVC.
	t.Run("single-node PVC is ReadWriteOncePod and uses the single-node class", func(t *testing.T) {
		var pvc corev1.PersistentVolumeClaim
		parseExample(t, "volumepool/pvc-single-node.yaml", &pvc)
		if !slices.Equal(pvc.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}) {
			t.Errorf("accessModes = %v, want [ReadWriteOncePod]", pvc.Spec.AccessModes)
		}
		if got := deref(pvc.Spec.StorageClassName); got != single.Name {
			t.Errorf("storageClassName = %q, want %q", got, single.Name)
		}
	})
}
