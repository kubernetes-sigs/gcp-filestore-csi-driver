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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"text/template"

	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/yaml"
)

// stubKubectl records calls, checks required flags and class names, and returns
// canned per-case responses from STUB_* environment variables.
const stubKubectl = `#!/usr/bin/env bash
set -euo pipefail
echo "kubectl $*" >> "$STUB_DIR/calls"
case "${1:-} ${2:-}" in
  "apply -k")
    [[ $# -eq 3 && -d "$3" ]] || { echo "unexpected apply -k: $*" >&2; exit 2; }
    exit 0 ;;
  "apply --dry-run=server")
    [[ $# -eq 4 && "$3" == "-f" && "$4" == "-" ]] || { echo "unexpected dry-run: $*" >&2; exit 2; }
    cat > "$STUB_DIR/dryrun.yaml"
    if [[ "${STUB_DRY_RUN_RC:-0}" -ne 0 ]]; then
      printf '%s\n' "${STUB_DRY_RUN_OUT:-dry-run error}" >&2
      exit "${STUB_DRY_RUN_RC}"
    fi
    printf '%s\n' "${STUB_DRY_RUN_OUT:-storageclass.storage.k8s.io/${STUB_WANT_SC_NAME} configured (server dry run)}"
    exit 0 ;;
  "apply -f")
    [[ $# -eq 3 && "$3" == "-" ]] || { echo "unexpected apply -f: $*" >&2; exit 2; }
    cat > "$STUB_DIR/applied.yaml"
    exit 0 ;;
  "patch --local")
    [[ "$*" == *"-f -"* && "$*" == *"--type=merge"* && "$*" == *"-p {}"* && "$*" == *"-o go-template="* ]] || {
      echo "unexpected patch args: $*" >&2; exit 2
    }
    cat > /dev/null
    if [[ "$*" == *"{{.provisioner}}"* ]]; then
      printf '%s' "${STUB_WANT_PROVISIONER}"
    elif [[ "$*" == *"go-template="*reclaimPolicy* ]]; then
      printf '%s' "${STUB_WANT_IMMUTABLE}"
    else
      echo "unexpected patch -o flag: $*" >&2; exit 2
    fi
    exit 0 ;;
  "get storageclass")
    [[ "$*" == *" -- ${STUB_WANT_SC_NAME}" ]] || { echo "unexpected get args/name: $*" >&2; exit 2; }
    case "${STUB_SC_STATE:-}" in
      error) echo "error: Unauthorized" >&2; exit 1 ;;
      missing)
        [[ "$*" == *"--ignore-not-found"* ]] || { echo "Error from server (NotFound)" >&2; exit 1; }
        exit 0 ;;
      present)
        if [[ "$*" == *"{{.provisioner}}"* ]]; then
          [[ "$*" == *"--ignore-not-found"* ]] || { echo "missing --ignore-not-found: $*" >&2; exit 2; }
          printf '%s' "${STUB_HAVE_PROVISIONER}"
        elif [[ "$*" == *"go-template="*reclaimPolicy* ]]; then
          printf '%s' "${STUB_HAVE_IMMUTABLE}"
        else
          echo "unexpected get -o flag: $*" >&2; exit 2
        fi
        exit 0 ;;
      *) echo "unexpected STUB_SC_STATE: ${STUB_SC_STATE:-}" >&2; exit 2 ;;
    esac ;;
esac
echo "unexpected kubectl call: $*" >&2
exit 2
`

const stubGcloud = `#!/usr/bin/env bash
[[ "$*" == *get-iam-policy* ]] && echo "roles/file.editor"
exit 0
`

func bashQuote(t *testing.T, bash, s string) string {
	t.Helper()
	out, err := exec.Command(bash, "-c", `printf '%q' "$1"`, "_", s).Output()
	if err != nil {
		t.Fatalf("bash printf %%q %q: %v", s, err)
	}
	return string(out)
}

func renderSubstrateSCTmpl(rawTmpl, project, location, pool, scName string) string {
	return strings.NewReplacer(
		"<PROJECT_ID>", project, "<LOCATION>", location,
		"<VOLUMEPOOL_NAME>", pool, "<STORAGECLASS_NAME>", scName,
	).Replace(rawTmpl)
}

func writeTestFiles(t *testing.T, baseDir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(baseDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDeployScriptStorageClass runs deploy.sh with stub gcloud and kubectl and
// covers every StorageClass outcome row plus RBAC and temp-file failure cases.
func TestDeployScriptStorageClass(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	repoRoot := filepath.Join("..", "..", "..", "..")
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const (
		scriptRel      = "deploy/kubernetes/overlays/substrate/deploy.sh"
		saTmplRel      = "deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml.tmpl"
		scTmplRel      = "examples/kubernetes/substrate/storageclass.yaml.tmpl"
		wantProv       = "filestore.csi.storage.gke.io"
		customGSA      = "my-gsa@proj.iam.gserviceaccount.com"
		diffWarning    = "⚠️  [WARNING] StorageClass"
		applyErrMsg    = "❌ [ERROR] Failed to apply StorageClass"
		provWarning    = "may belong to another driver"
		completeBanner = "✅ Deployment complete!"
		defaultSCName  = "substrate-volumepool-sc"
		immBase        = "reclaimPolicy=Delete\nvolumeBindingMode=Immediate\nparameters.volume-pool=projects/proj/locations/us-central1/volumePools/pool\n"
		immWithOpts    = immBase + "parameters.mount-options=nolock,actimeo=60\n"
		immOldOpts     = immBase + "parameters.mount-options=vers=3\n"
		paramsErr      = `The StorageClass "sc1" is invalid: parameters: Forbidden: updates to parameters are forbidden.`
		declParamsErr  = `StorageClass.storage.k8s.io "sc1" is invalid: parameters: Invalid value: null: field is immutable`
		reclaimErr     = `The StorageClass "sc1" is invalid: reclaimPolicy: Forbidden: updates to reclaimPolicy are forbidden.`
		bindingErr     = `The StorageClass "sc1" is invalid: volumeBindingMode: Forbidden: updates to volumeBindingMode are forbidden.`
		rbacErr        = `Error from server (Forbidden): storageclasses.storage.k8s.io "sc1" is forbidden: User "system:serviceaccount:default:deployer" cannot patch resource "storageclasses" in API group "storage.k8s.io" at the cluster scope`
		webhookErr     = `Error from server (InternalError): error when applying "STDIN": Internal error occurred: failed calling webhook "validate.example.com": connection refused`
		apiDownErr     = `The connection to the server api.example.com:6443 was refused - did you specify the right host or port?`
	)
	scTmplRaw := read(scTmplRel)
	defaultRendered := renderSubstrateSCTmpl(scTmplRaw, "proj", "us-central1", "pool", "sc1")

	tests := []struct {
		name, state, haveProv, wantImm, haveImm, dryRunOut string
		dryRunRC, wantRC                                   int
		noDefaultFlags, runFromOverlayDir                  bool
		repoSubdir, wantSCName, wantRendered, wantLine     string
		args, env, wantOut, notWantOut, notWantCalls       []string
		wantApplied, wantReplaceFile                       bool
	}{
		{name: "missing class is created after dry run", state: "missing", wantApplied: true, notWantOut: []string{diffWarning, applyErrMsg}},
		{
			name: "default storageclass name is used when omitted in non-TTY", state: "missing", noDefaultFlags: true,
			args:       []string{"--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "pool"},
			wantSCName: defaultSCName, wantRendered: renderSubstrateSCTmpl(scTmplRaw, "proj", "us-central1", "pool", defaultSCName),
			wantApplied: true, notWantOut: []string{diffWarning},
		},
		{
			name: "env-var inputs configure project, location, volumepool and storageclass", state: "missing", noDefaultFlags: true,
			env:        []string{"PROJECT_ID=env-proj", "VOLUMEPOOL_LOCATION=europe-west1", "VOLUMEPOOL_NAME=env-pool", "STORAGECLASS_NAME=env-sc", "GCP_SERVICE_ACCOUNT=env-sa@env-proj.iam.gserviceaccount.com"},
			wantSCName: "env-sc", wantRendered: renderSubstrateSCTmpl(scTmplRaw, "env-proj", "europe-west1", "env-pool", "env-sc"),
			wantApplied: true, notWantOut: []string{diffWarning},
		},
		{
			name: "step 5 is skipped when volumepool location and name are omitted", noDefaultFlags: true,
			args: []string{"--project-id", "proj"}, notWantCalls: []string{"kubectl get storageclass", "kubectl apply --dry-run=server", "kubectl apply -f"},
		},
		{name: "same class passes dry run and is applied", state: "present", dryRunOut: "storageclass.storage.k8s.io/sc1 unchanged (server dry run)", wantApplied: true, notWantOut: []string{diffWarning, applyErrMsg}},
		{name: "mutable-only allowVolumeExpansion diff passes dry run and is applied", state: "present", wantApplied: true, notWantOut: []string{diffWarning, applyErrMsg}},
		{name: "mutable-only mountOptions diff passes dry run and is applied", state: "present", wantApplied: true, notWantOut: []string{diffWarning, applyErrMsg}},
		{name: "mutable-only allowedTopologies diff passes dry run and is applied", state: "present", wantApplied: true, notWantOut: []string{diffWarning, applyErrMsg}},
		{
			name: "only mount-options differs warns and leaves class unchanged", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: paramsErr, wantReplaceFile: true,
			wantOut:    []string{diffWarning, "kubectl replace --force -f ", "kubectl delete storageclass -- sc1", "--storageclass-name", "when they're next staged on a node"},
			wantLine:   "<SCRIPT_PATH_QUOTED> --project-id proj --volumepool-location us-central1 --volumepool-name pool --storageclass-name sc1",
			notWantOut: []string{applyErrMsg, "--service-account"},
		},
		{
			name: "only mount-options differs (K8s 1.36+ field is immutable) warns and leaves class unchanged", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: declParamsErr, wantReplaceFile: true,
			wantOut: []string{diffWarning, "kubectl replace --force -f ", "kubectl delete storageclass -- sc1"}, notWantOut: []string{applyErrMsg},
		},
		{
			name: "existing class missing mount-options warns and leaves class unchanged", state: "present", wantImm: immWithOpts, haveImm: immBase,
			dryRunRC: 1, dryRunOut: paramsErr, wantReplaceFile: true,
			wantOut: []string{diffWarning, "kubectl replace --force -f ", "kubectl delete storageclass -- sc1"}, notWantOut: []string{applyErrMsg},
		},
		{
			name: "re-run hint uses ./deploy.sh from overlay dir and quotes spaces", state: "present",
			wantImm: strings.ReplaceAll(immWithOpts, "/pool\n", "/my pool\n"), haveImm: strings.ReplaceAll(immOldOpts, "/pool\n", "/my pool\n"),
			dryRunRC: 1, dryRunOut: paramsErr, noDefaultFlags: true, runFromOverlayDir: true,
			args:         []string{"--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "my pool", "--storageclass-name", "sc1"},
			wantRendered: renderSubstrateSCTmpl(scTmplRaw, "proj", "us-central1", "my pool", "sc1"), wantReplaceFile: true,
			wantOut:    []string{diffWarning, "kubectl replace --force -f ", "kubectl delete storageclass -- sc1"},
			notWantOut: []string{applyErrMsg, "//substrate-storageclass."},
			wantLine:   "./deploy.sh --project-id proj --volumepool-location us-central1 --volumepool-name my\\ pool --storageclass-name sc1",
		},
		{
			name: "re-run hint shell-quotes script path with spaces and keeps custom GSA", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: paramsErr, repoSubdir: "repo with spaces", args: []string{"--service-account", customGSA}, wantReplaceFile: true,
			wantOut: []string{diffWarning, "kubectl replace --force -f "}, wantLine: "<SCRIPT_PATH_QUOTED> --project-id proj --volumepool-location us-central1 --volumepool-name pool --storageclass-name sc1 --service-account " + customGSA,
		},
		{
			name: "custom service account from env is kept in re-run hint", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: paramsErr, env: []string{"GCP_SERVICE_ACCOUNT=" + customGSA}, wantReplaceFile: true,
			wantOut: []string{diffWarning}, wantLine: "<SCRIPT_PATH_QUOTED> --project-id proj --volumepool-location us-central1 --volumepool-name pool --storageclass-name sc1 --service-account " + customGSA,
		},
		{
			name: "unwritable TMPDIR falls back to delete and re-run hint with exit 0", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: paramsErr, env: []string{"TMPDIR=/nonexistent-dir-for-deploy-sh-test"},
			wantOut: []string{diffWarning, "kubectl delete storageclass -- sc1"}, notWantOut: []string{"kubectl replace --force -f", applyErrMsg},
			wantLine: "<SCRIPT_PATH_QUOTED> --project-id proj --volumepool-location us-central1 --volumepool-name pool --storageclass-name sc1",
		},
		{
			name: "different volume-pool fails with API error and leaves class unchanged", state: "present", wantImm: immWithOpts,
			haveImm: strings.ReplaceAll(immWithOpts, "/pool\n", "/other-pool\n"), dryRunRC: 1, dryRunOut: paramsErr, wantRC: 1,
			wantOut: []string{applyErrMsg, "updates to parameters are forbidden"}, notWantOut: []string{diffWarning, "kubectl replace", "kubectl delete storageclass"},
		},
		{
			name: "different volume-pool and mount-options fails with API error", state: "present", wantImm: immWithOpts,
			haveImm: strings.ReplaceAll(immOldOpts, "/pool\n", "/other-pool\n"), dryRunRC: 1, dryRunOut: declParamsErr, wantRC: 1,
			wantOut: []string{applyErrMsg, "field is immutable"}, notWantOut: []string{diffWarning, "kubectl replace", "kubectl delete storageclass"},
		},
		{
			name: "extra parameter key fails with API error", state: "present", wantImm: immWithOpts, haveImm: immWithOpts + "parameters.extra-key=extra-val\n",
			dryRunRC: 1, dryRunOut: paramsErr, wantRC: 1, wantOut: []string{applyErrMsg, "updates to parameters are forbidden"}, notWantOut: []string{diffWarning},
		},
		{
			name: "different reclaimPolicy fails with API error", state: "present", wantImm: immWithOpts, haveImm: strings.ReplaceAll(immWithOpts, "Delete", "Retain"),
			dryRunRC: 1, dryRunOut: reclaimErr, wantRC: 1, wantOut: []string{applyErrMsg, "updates to reclaimPolicy are forbidden"}, notWantOut: []string{diffWarning},
		},
		{
			name: "different volumeBindingMode fails with API error", state: "present", wantImm: immWithOpts, haveImm: strings.ReplaceAll(immWithOpts, "Immediate", "WaitForFirstConsumer"),
			dryRunRC: 1, dryRunOut: bindingErr, wantRC: 1, wantOut: []string{applyErrMsg, "updates to volumeBindingMode are forbidden"}, notWantOut: []string{diffWarning},
		},
		{
			name: "other provisioner fails before dry run without delete hint", state: "present", haveProv: "example.com/other", wantRC: 1,
			wantOut: []string{provWarning, "example.com/other"}, notWantOut: []string{"kubectl delete storageclass", "kubectl replace", diffWarning},
			notWantCalls: []string{"kubectl apply --dry-run=server", "kubectl apply -f"},
		},
		{
			name: "other provisioner without parameters fails before dry run", state: "present", haveProv: "kubernetes.io/no-provisioner", wantRC: 1,
			wantOut: []string{provWarning, "kubernetes.io/no-provisioner"}, notWantOut: []string{"kubectl delete storageclass", "kubectl replace", diffWarning},
			notWantCalls: []string{"kubectl apply --dry-run=server", "kubectl apply -f"},
		},
		{
			name: "RBAC Forbidden dry-run error fails even if class has mount-options diff", state: "present", wantImm: immWithOpts, haveImm: immOldOpts,
			dryRunRC: 1, dryRunOut: rbacErr, wantRC: 1, wantOut: []string{applyErrMsg, "Forbidden", "cannot patch resource"},
			notWantOut: []string{diffWarning, "kubectl replace", "kubectl delete storageclass"},
		},
		{name: "webhook dry-run error fails", state: "present", dryRunRC: 1, dryRunOut: webhookErr, wantRC: 1, wantOut: []string{applyErrMsg, "failed calling webhook"}, notWantOut: []string{diffWarning}},
		{name: "API unavailable dry-run error fails", state: "missing", dryRunRC: 1, dryRunOut: apiDownErr, wantRC: 1, wantOut: []string{applyErrMsg, "connection to the server"}, notWantOut: []string{diffWarning}},
		{name: "spurious immutable-parameters error with no diff fails", state: "present", wantImm: immWithOpts, haveImm: immWithOpts, dryRunRC: 1, dryRunOut: paramsErr, wantRC: 1, wantOut: []string{applyErrMsg, "updates to parameters are forbidden"}, notWantOut: []string{diffWarning}},
		{name: "kubectl get error stops the script", state: "error", wantRC: 1, notWantCalls: []string{"kubectl apply --dry-run=server", "kubectl apply -f"}},
	}

	overlayFiles := map[string]string{scriptRel: read(scriptRel), saTmplRel: read(saTmplRel), scTmplRel: scTmplRaw}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repoSubdir := tc.repoSubdir
			if repoSubdir == "" {
				repoSubdir = "repo"
			}
			writeTestFiles(t, filepath.Join(dir, repoSubdir), overlayFiles)
			bin := filepath.Join(dir, "bin")
			writeTestFiles(t, bin, map[string]string{"kubectl": stubKubectl, "gcloud": stubGcloud})

			scriptPath := filepath.Join(dir, repoSubdir, scriptRel)
			invokePath := scriptPath
			if tc.runFromOverlayDir {
				invokePath = "./deploy.sh"
			}
			args := []string{invokePath}
			if !tc.noDefaultFlags {
				args = append(args, "--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "pool", "--storageclass-name", "sc1")
			}
			args = append(args, tc.args...)

			wantSCName, wantRendered := tc.wantSCName, tc.wantRendered
			if wantSCName == "" {
				wantSCName = "sc1"
			}
			if wantRendered == "" {
				wantRendered = defaultRendered
			}
			haveProv, wantImm, haveImm := tc.haveProv, tc.wantImm, tc.haveImm
			if haveProv == "" && tc.state == "present" {
				haveProv = wantProv
			}
			if wantImm == "" {
				wantImm = immBase
			}
			if haveImm == "" {
				haveImm = wantImm
			}
			wantDryRun := tc.wantApplied || tc.dryRunRC != 0

			cmd := exec.Command(bash, args...)
			if tc.runFromOverlayDir {
				cmd.Dir = filepath.Dir(scriptPath)
			}
			cmd.Env = append(os.Environ(),
				"PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+dir+"/", "STUB_DIR="+dir,
				"STUB_SC_STATE="+tc.state, "STUB_WANT_SC_NAME="+wantSCName,
				"STUB_WANT_PROVISIONER="+wantProv, "STUB_HAVE_PROVISIONER="+haveProv,
				"STUB_WANT_IMMUTABLE="+wantImm, "STUB_HAVE_IMMUTABLE="+haveImm,
				fmt.Sprintf("STUB_DRY_RUN_RC=%d", tc.dryRunRC), "STUB_DRY_RUN_OUT="+tc.dryRunOut,
				"PROJECT_ID=", "GCP_SERVICE_ACCOUNT=", "VOLUMEPOOL_LOCATION=", "VOLUMEPOOL_NAME=", "STORAGECLASS_NAME=",
			)
			cmd.Env = append(cmd.Env, tc.env...)
			var stdoutBuf, stderrBuf bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
			err := cmd.Run()
			stdout, stderr := stdoutBuf.String(), stderrBuf.String()
			out := stdout + stderr
			var exitErr *exec.ExitError
			if err != nil && !errors.As(err, &exitErr) {
				t.Fatalf("deploy.sh didn't run: %v", err)
			}
			if got := cmd.ProcessState.ExitCode(); got != tc.wantRC {
				t.Fatalf("exit code = %d, want %d; stdout:\n%s\nstderr:\n%s", got, tc.wantRC, stdout, stderr)
			}
			if (tc.wantRC == 0) != strings.Contains(stdout, completeBanner) {
				t.Errorf("completion banner presence = %t for exit %d; stdout:\n%s", strings.Contains(stdout, completeBanner), tc.wantRC, stdout)
			}

			callsBytes, callsErr := os.ReadFile(filepath.Join(dir, "calls"))
			calls := string(callsBytes)
			if callsErr != nil || !strings.Contains(calls, "kubectl apply -k ") {
				t.Errorf("deploy.sh didn't apply overlay; calls:\n%s", calls)
			}
			dryRunIdx := strings.Index(calls, "kubectl apply --dry-run=server -f -")
			applyIdx := strings.Index(calls, "kubectl apply -f -")
			if wantDryRun && dryRunIdx == -1 {
				t.Errorf("expected dry-run call; calls:\n%s", calls)
			}
			if tc.wantApplied && (dryRunIdx == -1 || applyIdx == -1 || dryRunIdx > applyIdx) {
				t.Errorf("real apply must follow passing dry run; calls:\n%s", calls)
			}
			if !tc.wantApplied && (applyIdx != -1 || strings.Contains(calls, "kubectl replace")) {
				t.Errorf("StorageClass should stay unchanged, calls:\n%s", calls)
			}
			assertSubstrings := func(label, haystack string, want, notWant []string) {
				for _, s := range want {
					if !strings.Contains(haystack, s) {
						t.Errorf("%s missing %q;\n%s", label, s, haystack)
					}
				}
				for _, s := range notWant {
					if strings.Contains(haystack, s) {
						t.Errorf("%s unexpectedly contains %q;\n%s", label, s, haystack)
					}
				}
			}
			assertSubstrings("calls", calls, nil, tc.notWantCalls)
			assertSubstrings("output", out, tc.wantOut, tc.notWantOut)
			if wantDryRun {
				if dryRunYAML, err := os.ReadFile(filepath.Join(dir, "dryrun.yaml")); err != nil || strings.TrimSpace(string(dryRunYAML)) != strings.TrimSpace(wantRendered) {
					t.Errorf("dry-run manifest mismatch (err=%v):\n%s", err, dryRunYAML)
				}
			}
			applied, readErr := os.ReadFile(filepath.Join(dir, "applied.yaml"))
			if (readErr == nil) != tc.wantApplied || (tc.wantApplied && strings.TrimSpace(string(applied)) != strings.TrimSpace(wantRendered)) {
				t.Errorf("applied = %t (want %t), manifest:\n%s", readErr == nil, tc.wantApplied, applied)
			}
			if tc.wantReplaceFile {
				matches, globErr := filepath.Glob(filepath.Join(dir, "substrate-storageclass.*"))
				if globErr != nil || len(matches) != 1 {
					t.Fatalf("expected 1 temp manifest in %s, got %v (err=%v); stderr:\n%s", dir, matches, globErr, stderr)
				}
				if tempContent, err := os.ReadFile(matches[0]); err != nil || strings.TrimSpace(string(tempContent)) != strings.TrimSpace(wantRendered) {
					t.Errorf("temp manifest mismatch (err=%v):\n%s", err, tempContent)
				}
				if q := bashQuote(t, bash, matches[0]); !strings.Contains(stderr, "kubectl replace --force -f "+q) {
					t.Errorf("stderr missing kubectl replace --force -f %s; stderr:\n%s", q, stderr)
				}
			}
			if tc.wantLine != "" {
				wantLine := strings.ReplaceAll(tc.wantLine, "<SCRIPT_PATH_QUOTED>", bashQuote(t, bash, invokePath))
				found := false
				for _, line := range strings.Split(out, "\n") {
					if strings.TrimSpace(line) == wantLine {
						found = true
					}
				}
				if !found {
					t.Errorf("output has no line %q; output:\n%s", wantLine, out)
				}
			}
		})
	}
}

// TestDeployScriptImmutableTemplate renders deploy.sh's SC_IMMUTABLE_TEMPLATE
// against real StorageClass objects with kubectl's missingkey=default semantics.
func TestDeployScriptImmutableTemplate(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..", "..")
	script, err := os.ReadFile(filepath.Join(repoRoot, "deploy/kubernetes/overlays/substrate/deploy.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*SC_IMMUTABLE_TEMPLATE='([^']*)'$`).FindSubmatch(script)
	if m == nil {
		t.Fatal("SC_IMMUTABLE_TEMPLATE not found in deploy.sh")
	}
	tmpl, err := template.New("immutable").Option("missingkey=default").Parse(string(m[1]))
	if err != nil {
		t.Fatalf("SC_IMMUTABLE_TEMPLATE doesn't parse: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "examples/kubernetes/substrate/storageclass.yaml.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		withOptsAndExtra = "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: sc1\nprovisioner: filestore.csi.storage.gke.io\nreclaimPolicy: Delete\nvolumeBindingMode: Immediate\nparameters:\n  mount-options: \"vers=3\"\n  extra: v\n  volume-pool: projects/proj/locations/us-central1/volumePools/pool\n"
		noParams         = "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: sc1\nprovisioner: filestore.csi.storage.gke.io\nreclaimPolicy: Delete\nvolumeBindingMode: WaitForFirstConsumer\n"
	)
	for _, tc := range []struct{ name, yaml string }{
		{"rendered repo template", renderSubstrateSCTmpl(string(raw), "proj", "us-central1", "pool", "sc1")},
		{"class with mount-options and extra param", withOptsAndExtra},
		{"class without parameters", noParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sc storagev1.StorageClass
			if err := yaml.Unmarshal([]byte(tc.yaml), &sc); err != nil {
				t.Fatal(err)
			}
			roundTrip, err := yaml.Marshal(&sc)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]interface{}
			if err := yaml.Unmarshal(roundTrip, &obj); err != nil {
				t.Fatal(err)
			}
			var got, want bytes.Buffer
			if err := tmpl.Execute(&got, obj); err != nil {
				t.Fatalf("SC_IMMUTABLE_TEMPLATE failed: %v", err)
			}
			fmt.Fprintf(&want, "reclaimPolicy=%s\nvolumeBindingMode=%s\n", *sc.ReclaimPolicy, *sc.VolumeBindingMode)
			keys := make([]string, 0, len(sc.Parameters))
			for k := range sc.Parameters {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(&want, "parameters.%s=%s\n", k, sc.Parameters[k])
			}
			if got.String() != want.String() {
				t.Errorf("got:\n%s\nwant:\n%s", got.String(), want.String())
			}
		})
	}
}
