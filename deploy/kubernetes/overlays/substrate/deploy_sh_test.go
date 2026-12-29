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
// canned per-case responses from STUB_* environment variables. It saves the
// manifests it receives to dryrun.yaml, applied.yaml and replaced.yaml. It
// serves the Substrate v1.0.x CSIDriverConfig CRD, so deploy.sh, which finds no
// kubectl-ate on the test PATH, takes the v1.0.x StorageClass path. STUB_NODE_DS
// ("present", "error", or anything else for missing) is the existing node
// DaemonSet, and STUB_ROLLOUT_RC is the exit code of its rollout status.
const stubKubectl = `#!/usr/bin/env bash
set -euo pipefail
echo "kubectl $*" >> "$STUB_DIR/calls"
case "${1:-} ${2:-}" in
  "apply -k")
    [[ ( $# -eq 3 || ( $# -eq 4 && "$4" == "--selector=role=node-plugin" ) ) && -d "$3" ]] || { echo "unexpected apply -k: $*" >&2; exit 2; }
    if [[ $# -eq 4 && "${STUB_NODE_APPLY_RC:-0}" -ne 0 ]]; then
      echo "error: unable to recognize daemonset: the server is currently unable to handle the request" >&2
      exit "${STUB_NODE_APPLY_RC}"
    fi
    exit 0 ;;
  "-n gcp-filestore-csi-driver")
    case "${3:-} ${4:-}" in
      "get daemonset")
        [[ "$*" == "-n gcp-filestore-csi-driver get daemonset gcp-filestore-csi-node --ignore-not-found -o name" ]] || { echo "unexpected get daemonset: $*" >&2; exit 2; }
        case "${STUB_NODE_DS:-}" in
          present) echo "daemonset.apps/gcp-filestore-csi-node" ;;
          error) echo "error: You must be logged in to the server (Unauthorized)" >&2; exit 1 ;;
        esac
        exit 0 ;;
      "rollout status")
        [[ $# -eq 6 && "$5" == "daemonset/gcp-filestore-csi-node" && "$6" == --timeout=* ]] || { echo "unexpected rollout status: $*" >&2; exit 2; }
        if [[ "${STUB_ROLLOUT_RC:-0}" -ne 0 ]]; then
          echo "error: timed out waiting for the condition" >&2
          exit "${STUB_ROLLOUT_RC}"
        fi
        echo "daemon set \"gcp-filestore-csi-node\" successfully rolled out"
        exit 0 ;;
    esac ;;
  "get crd")
    [[ "$*" == "get crd csidriverconfigs.ate.dev" ]] || { echo "unexpected get crd: $*" >&2; exit 2; }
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
    if [[ $# -eq 3 && "$3" == */csi_driver_config.yaml ]]; then exit 0; fi
    [[ $# -eq 3 && "$3" == "-" ]] || { echo "unexpected apply -f: $*" >&2; exit 2; }
    cat > "$STUB_DIR/applied.yaml"
    exit 0 ;;
  "replace --force")
    [[ $# -eq 5 && "$3" == "--save-config" && "$4" == "-f" && "$5" == "-" ]] || { echo "unexpected replace: $*" >&2; exit 2; }
    cat > "$STUB_DIR/replaced.yaml"
    if [[ "${STUB_REPLACE_RC:-0}" -ne 0 ]]; then
      echo "Error from server (Forbidden): storageclasses.storage.k8s.io \"${STUB_WANT_SC_NAME}\" is forbidden" >&2
      exit "${STUB_REPLACE_RC}"
    fi
    echo "storageclass.storage.k8s.io/${STUB_WANT_SC_NAME} replaced"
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
  "auth can-i")
    [[ "$*" == *" --all-namespaces" ]] || { echo "missing --all-namespaces: $*" >&2; exit 2; }
    case "${3:-} ${4:-}" in
      "delete storageclass/${STUB_WANT_SC_NAME}") answer="${STUB_CAN_I_DELETE:-yes}" ;;
      "create storageclass") answer="${STUB_CAN_I_CREATE:-yes}" ;;
      *) echo "unexpected auth can-i: $*" >&2; exit 2 ;;
    esac
    if [[ "${answer}" == "error" ]]; then
      echo "error: You must be logged in to the server (Unauthorized)" >&2
      exit 1
    fi
    echo "${answer}"
    [[ "${answer}" == "yes" ]]
    exit ;;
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
        elif [[ "$*" == *"go-template="*is-default-class* ]]; then
          printf '%s' "${STUB_HAVE_DEFAULT_CLASS:-}"
        elif [[ "$*" == *"-o yaml"* ]]; then
          if [[ "${STUB_GET_YAML_RC:-0}" -ne 0 ]]; then
            echo "error: the server was unable to return a response in the time allotted" >&2
            exit "${STUB_GET_YAML_RC}"
          fi
          printf 'apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  creationTimestamp: "2026-01-02T03:04:05Z"\n  name: %s\n  resourceVersion: "4242"\n  uid: 0a1b2c3d-live-class-uid\nparameters:\n  mount-options: live-class-opts\nprovisioner: %s\n' "${STUB_WANT_SC_NAME}" "${STUB_HAVE_PROVISIONER}"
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

const (
	deployScriptRel = "deploy/kubernetes/overlays/substrate/deploy.sh"
	deploySATmplRel = "deploy/kubernetes/overlays/substrate/serviceaccount_patch.yaml.tmpl"
	deploySCTmplRel = "examples/kubernetes/substrate/storageclass.yaml.tmpl"
	scProvisioner   = "filestore.csi.storage.gke.io"
	customGSA       = "my-gsa@proj.iam.gserviceaccount.com"
	defaultSCName   = "substrate-volumepool-sc"

	diffWarning    = "⚠️  [WARNING] StorageClass"
	applyErrMsg    = "❌ [ERROR] Failed to apply StorageClass"
	replaceErrMsg  = "❌ [ERROR] Failed to replace StorageClass"
	replacingMsg   = "🔁 Replacing StorageClass"
	provWarning    = "may belong to another driver"
	completeBanner = "✅ Deployment complete!"

	mountOptsWarning    = "already exists with different parameters.mount-options"
	defaultClassWarning = "is the cluster's default StorageClass"
	currentClassMsg     = "Current StorageClass 'sc1'. To restore it"
	permissionErrMsg    = "Couldn't confirm that you can delete and create StorageClasses"
	replaceValueErrMsg  = "REPLACE_STORAGECLASS must be true or false"

	dryRunCall  = "kubectl apply --dry-run=server -f -"
	applyCall   = "kubectl apply -f -"
	replaceCall = "kubectl replace --force --save-config -f -"

	immBase     = "reclaimPolicy=Delete\nvolumeBindingMode=Immediate\nparameters.volume-pool=projects/proj/locations/us-central1/volumePools/pool\n"
	immWithOpts = immBase + "parameters.mount-options=nolock,actimeo=60\n"
	immOldOpts  = immBase + "parameters.mount-options=vers=3\n"

	// API errors that the stub returns from the dry run. deploy.sh only prints
	// them; it doesn't parse them. paramsErr and reclaimErr are the messages
	// from before Kubernetes 1.36. bindingErr and declParamsErr use the "field
	// is immutable" form; declParamsErr is the 1.36+ declarative-validation
	// message, as returned by a 1.37 cluster.
	paramsErr     = `The StorageClass "sc1" is invalid: parameters: Forbidden: updates to parameters are forbidden.`
	declParamsErr = `The StorageClass "sc1" is invalid: parameters: Invalid value: null: field is immutable`
	reclaimErr    = `The StorageClass "sc1" is invalid: reclaimPolicy: Forbidden: updates to reclaimPolicy are forbidden.`
	bindingErr    = `The StorageClass "sc1" is invalid: volumeBindingMode: Invalid value: "WaitForFirstConsumer": field is immutable`
	rbacErr       = `Error from server (Forbidden): storageclasses.storage.k8s.io "sc1" is forbidden: User "system:serviceaccount:default:deployer" cannot patch resource "storageclasses" in API group "storage.k8s.io" at the cluster scope`
	webhookErr    = `Error from server (InternalError): error when applying "STDIN": Internal error occurred: failed calling webhook "validate.example.com": connection refused`
	apiDownErr    = `The connection to the server api.example.com:6443 was refused - did you specify the right host or port?`

	// defaultRerunLine is the re-run command deploy.sh prints for the default
	// flags; <SCRIPT_PATH_QUOTED> is replaced with the shell-quoted script path.
	defaultRerunLine = "<SCRIPT_PATH_QUOTED> --project-id proj --volumepool-location us-central1 --volumepool-name pool --storageclass-name sc1"
)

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

// writeTestFiles writes files that tests read or pass to bash, so none is
// executable: only TestMain writes executables (see stubBinDir).
func writeTestFiles(t *testing.T, baseDir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(baseDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// stubBinDir holds the stub kubectl and gcloud. TestMain writes them once,
// before any test runs: writing an executable while parallel subtests fork
// child processes can make exec fail with "text file busy" (golang/go#22315).
var stubBinDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "deploy-sh-stubs-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for name, content := range map[string]string{"kubectl": stubKubectl, "gcloud": stubGcloud} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	stubBinDir = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// renderDefaultSC renders the StorageClass template for the default flags.
func renderDefaultSC(t *testing.T) string {
	t.Helper()
	return renderSubstrateSCTmpl(readRepoFile(t, deploySCTmplRel), "proj", "us-central1", "pool", "sc1")
}

// deployOpts configures one deploy.sh run against the stub kubectl.
type deployOpts struct {
	// state is the existing StorageClass: "missing", "present", "error", or
	// "" when step 5 is skipped.
	state string
	// haveProv is the existing provisioner. It defaults to scProvisioner when
	// state is "present".
	haveProv string
	// wantImm is the template's immutable fields. It defaults to immBase.
	wantImm string
	// haveImm is the existing class's immutable fields. It defaults to wantImm.
	haveImm   string
	dryRunRC  int
	dryRunOut string
	replaceRC int
	// canIDelete and canICreate are what `kubectl auth can-i` answers for
	// deleting the class and creating StorageClasses. They default to "yes";
	// "error" makes the check itself fail with nothing on stdout.
	canIDelete string
	canICreate string
	// getYAMLRC is the exit code of `kubectl get storageclass -o yaml`.
	getYAMLRC int
	// haveDefaultClass is what the existing class's is-default-class
	// template prints, for example "true/<no value>".
	haveDefaultClass string
	// exitsBeforeOverlay is set when deploy.sh should exit before it applies
	// the whole overlay.
	exitsBeforeOverlay bool
	// nodeDS is the existing node DaemonSet: "present", "error", or "" for
	// missing (a new cluster).
	nodeDS string
	// rolloutRC is the exit code of the node DaemonSet rollout status.
	rolloutRC int
	// nodeApplyRC is the exit code of the node-first apply of the DaemonSet.
	nodeApplyRC int
	// noDefaultFlags omits the default --project-id proj
	// --volumepool-location us-central1 --volumepool-name pool
	// --storageclass-name sc1 flags.
	noDefaultFlags bool
	// runFromOverlayDir runs ./deploy.sh from the overlay directory.
	runFromOverlayDir bool
	// repoSubdir is where the repo files are copied. It defaults to "repo".
	repoSubdir string
	args       []string
	env        []string
	// wantSCName is the class name the stub expects. It defaults to "sc1".
	wantSCName string
}

// deployResult is the outcome of one deploy.sh run.
type deployResult struct {
	rc     int
	stdout string
	stderr string
	// calls lists the kubectl calls, one per line.
	calls string
	// invokePath is the script path deploy.sh was invoked with.
	invokePath string
	// dir holds the manifests the stub saved.
	dir string
}

func (r deployResult) out() string { return r.stdout + r.stderr }

// runDeploy runs deploy.sh with stub gcloud and kubectl. It fails the test if
// the script didn't run, didn't apply the overlay, or printed the completion
// banner on failure (or didn't print it on success).
func runDeploy(t *testing.T, o deployOpts) deployResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	dir := t.TempDir()
	repoSubdir := o.repoSubdir
	if repoSubdir == "" {
		repoSubdir = "repo"
	}
	writeTestFiles(t, filepath.Join(dir, repoSubdir), map[string]string{
		deployScriptRel: readRepoFile(t, deployScriptRel),
		deploySATmplRel: readRepoFile(t, deploySATmplRel),
		deploySCTmplRel: readRepoFile(t, deploySCTmplRel),
	})

	scriptPath := filepath.Join(dir, repoSubdir, deployScriptRel)
	invokePath := scriptPath
	if o.runFromOverlayDir {
		invokePath = "./deploy.sh"
	}
	args := []string{invokePath}
	if !o.noDefaultFlags {
		args = append(args, "--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "pool", "--storageclass-name", "sc1")
	}
	args = append(args, o.args...)

	wantSCName := o.wantSCName
	if wantSCName == "" {
		wantSCName = "sc1"
	}
	haveProv := o.haveProv
	if haveProv == "" && o.state == "present" {
		haveProv = scProvisioner
	}
	wantImm := o.wantImm
	if wantImm == "" {
		wantImm = immBase
	}
	haveImm := o.haveImm
	if haveImm == "" {
		haveImm = wantImm
	}

	cmd := exec.Command(bash, args...)
	if o.runFromOverlayDir {
		cmd.Dir = filepath.Dir(scriptPath)
	}
	cmd.Env = append(os.Environ(),
		// System directories only, so a kubectl-ate on the host's PATH can't
		// switch deploy.sh to the Substrate v1.1+ path.
		"PATH="+stubBinDir+":/usr/bin:/bin",
		"STUB_DIR="+dir,
		"STUB_SC_STATE="+o.state,
		"STUB_WANT_SC_NAME="+wantSCName,
		"STUB_WANT_PROVISIONER="+scProvisioner,
		"STUB_HAVE_PROVISIONER="+haveProv,
		"STUB_WANT_IMMUTABLE="+wantImm,
		"STUB_HAVE_IMMUTABLE="+haveImm,
		fmt.Sprintf("STUB_DRY_RUN_RC=%d", o.dryRunRC),
		"STUB_DRY_RUN_OUT="+o.dryRunOut,
		fmt.Sprintf("STUB_REPLACE_RC=%d", o.replaceRC),
		"STUB_CAN_I_DELETE="+o.canIDelete,
		"STUB_CAN_I_CREATE="+o.canICreate,
		fmt.Sprintf("STUB_GET_YAML_RC=%d", o.getYAMLRC),
		"STUB_HAVE_DEFAULT_CLASS="+o.haveDefaultClass,
		"STUB_NODE_DS="+o.nodeDS,
		fmt.Sprintf("STUB_ROLLOUT_RC=%d", o.rolloutRC),
		fmt.Sprintf("STUB_NODE_APPLY_RC=%d", o.nodeApplyRC),
		"NODE_ROLLOUT_TIMEOUT=",
		"PROJECT_ID=",
		"GCP_SERVICE_ACCOUNT=",
		"VOLUMEPOOL_LOCATION=",
		"VOLUMEPOOL_NAME=",
		"STORAGECLASS_NAME=",
		"REPLACE_STORAGECLASS=",
	)
	cmd.Env = append(cmd.Env, o.env...)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
	err = cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("deploy.sh didn't run: %v", err)
	}
	callsBytes, _ := os.ReadFile(filepath.Join(dir, "calls"))
	r := deployResult{
		rc:         cmd.ProcessState.ExitCode(),
		stdout:     stdoutBuf.String(),
		stderr:     stderrBuf.String(),
		calls:      string(callsBytes),
		invokePath: invokePath,
		dir:        dir,
	}
	if (r.rc == 0) != strings.Contains(r.stdout, completeBanner) {
		t.Errorf("completion banner presence = %t for exit %d; stdout:\n%s", strings.Contains(r.stdout, completeBanner), r.rc, r.stdout)
	}
	if got := r.callIndex(fullOverlayApply) >= 0; got == o.exitsBeforeOverlay {
		t.Errorf("overlay applied = %t, want %t; calls:\n%s", got, !o.exitsBeforeOverlay, r.calls)
	}
	return r
}

// fullOverlayApply matches the call that applies the whole overlay, as opposed
// to the node-first call that applies only the node DaemonSet. The overlay
// path can contain spaces, so both match on the directory's last elements.
var fullOverlayApply = regexp.MustCompile(`^kubectl apply -k .*/overlays/substrate$`)

// nodeFirstApply matches the call that applies only the node DaemonSet.
var nodeFirstApply = regexp.MustCompile(`^kubectl apply -k .*/overlays/substrate --selector=role=node-plugin$`)

// nodeRolloutStatus matches the call that waits for the node DaemonSet rollout.
var nodeRolloutStatus = regexp.MustCompile(`^kubectl -n gcp-filestore-csi-driver rollout status daemonset/gcp-filestore-csi-node --timeout=`)

// callIndex returns the index of the first kubectl call matching re, or -1.
func (r deployResult) callIndex(re *regexp.Regexp) int {
	for i, line := range strings.Split(strings.TrimSpace(r.calls), "\n") {
		if re.MatchString(line) {
			return i
		}
	}
	return -1
}

// wantExit fails the test now if deploy.sh didn't exit with want.
func (r deployResult) wantExit(t *testing.T, want int) {
	t.Helper()
	if r.rc != want {
		t.Fatalf("exit code = %d, want %d; stdout:\n%s\nstderr:\n%s", r.rc, want, r.stdout, r.stderr)
	}
}

// wantCall checks whether deploy.sh made a kubectl call containing call.
func (r deployResult) wantCall(t *testing.T, call string, want bool) {
	t.Helper()
	if got := strings.Contains(r.calls, call); got != want {
		t.Errorf("call %q made = %t, want %t; calls:\n%s", call, got, want, r.calls)
	}
}

// wantManifest checks that the stub saved want to name.
func (r deployResult) wantManifest(t *testing.T, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(want) {
		t.Errorf("%s mismatch (err=%v):\n%s\nwant:\n%s", name, err, got, want)
	}
}

// wantOutput checks the combined output for wanted and unwanted substrings.
func (r deployResult) wantOutput(t *testing.T, want, notWant []string) {
	t.Helper()
	out := r.out()
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Errorf("output missing %q;\n%s", s, out)
		}
	}
	for _, s := range notWant {
		if strings.Contains(out, s) {
			t.Errorf("output unexpectedly contains %q;\n%s", s, out)
		}
	}
}

// wantLine checks that the output has a line equal to want after trimming
// spaces, with <SCRIPT_PATH_QUOTED> replaced by the shell-quoted script path.
func (r deployResult) wantLine(t *testing.T, want string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	want = strings.ReplaceAll(want, "<SCRIPT_PATH_QUOTED>", bashQuote(t, bash, r.invokePath))
	for _, line := range strings.Split(r.out(), "\n") {
		if strings.TrimSpace(line) == want {
			return
		}
	}
	t.Errorf("output has no line %q; output:\n%s", want, r.out())
}

// TestDeployScriptStorageClassSkipped checks that deploy.sh doesn't touch
// StorageClasses without --volumepool-location and --volumepool-name.
func TestDeployScriptStorageClassSkipped(t *testing.T) {
	t.Parallel()
	r := runDeploy(t, deployOpts{
		noDefaultFlags: true,
		args:           []string{"--project-id", "proj"},
	})
	r.wantExit(t, 0)
	r.wantCall(t, "kubectl get storageclass", false)
	r.wantCall(t, dryRunCall, false)
	r.wantCall(t, applyCall, false)
	r.wantCall(t, "kubectl replace", false)
}

// TestDeployScriptStorageClassApplied covers runs that create or apply the
// StorageClass after a passing server dry run.
func TestDeployScriptStorageClassApplied(t *testing.T) {
	t.Parallel()
	scTmplRaw := readRepoFile(t, deploySCTmplRel)
	tests := []struct {
		name string
		opts deployOpts
		// wantRendered defaults to the template rendered for the default flags.
		wantRendered string
		wantOut      []string
	}{
		{
			name:    "missing class is created",
			opts:    deployOpts{state: "missing"},
			wantOut: []string{"📦 Creating StorageClass 'sc1'"},
		},
		{
			name: "default storageclass name is used when omitted in non-TTY",
			opts: deployOpts{
				state:          "missing",
				noDefaultFlags: true,
				args:           []string{"--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "pool"},
				wantSCName:     defaultSCName,
			},
			wantRendered: renderSubstrateSCTmpl(scTmplRaw, "proj", "us-central1", "pool", defaultSCName),
		},
		{
			name: "env-var inputs configure project, location, volumepool and storageclass",
			opts: deployOpts{
				state:          "missing",
				noDefaultFlags: true,
				env: []string{
					"PROJECT_ID=env-proj",
					"VOLUMEPOOL_LOCATION=europe-west1",
					"VOLUMEPOOL_NAME=env-pool",
					"STORAGECLASS_NAME=env-sc",
					"GCP_SERVICE_ACCOUNT=env-sa@env-proj.iam.gserviceaccount.com",
				},
				wantSCName: "env-sc",
			},
			wantRendered: renderSubstrateSCTmpl(scTmplRaw, "env-proj", "europe-west1", "env-pool", "env-sc"),
		},
		{
			name:    "existing class whose dry run passes is applied",
			opts:    deployOpts{state: "present"},
			wantOut: []string{"📦 Applying StorageClass 'sc1'"},
		},
		{
			name: "--replace-storageclass with an identical class applies without replacing",
			opts: deployOpts{
				state: "present",
				args:  []string{"--replace-storageclass"},
			},
			wantOut: []string{"📦 Applying StorageClass 'sc1'"},
		},
		{
			name: "REPLACE_STORAGECLASS=true with a missing class creates it",
			opts: deployOpts{
				state: "missing",
				env:   []string{"REPLACE_STORAGECLASS=true"},
			},
			wantOut: []string{"📦 Creating StorageClass 'sc1'"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantRendered := tc.wantRendered
			if wantRendered == "" {
				wantRendered = renderDefaultSC(t)
			}
			r := runDeploy(t, tc.opts)
			r.wantExit(t, 0)
			dryRunIdx := strings.Index(r.calls, dryRunCall)
			applyIdx := strings.Index(r.calls, applyCall)
			if dryRunIdx == -1 || applyIdx == -1 || dryRunIdx > applyIdx {
				t.Errorf("real apply must follow passing dry run; calls:\n%s", r.calls)
			}
			r.wantCall(t, "kubectl replace", false)
			r.wantManifest(t, "dryrun.yaml", wantRendered)
			r.wantManifest(t, "applied.yaml", wantRendered)
			r.wantOutput(t, tc.wantOut, []string{diffWarning, applyErrMsg, replacingMsg})
		})
	}
}

// TestDeployScriptStorageClassReplaced covers runs where only
// parameters.mount-options differs and replacing is requested.
func TestDeployScriptStorageClassReplaced(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts deployOpts
		// wantDefaultWarning is whether deploy.sh warns that the class is the
		// cluster default.
		wantDefaultWarning bool
	}{
		{
			name: "--replace-storageclass replaces class whose mount-options differs",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
				args:    []string{"--replace-storageclass"},
			},
		},
		{
			name: "REPLACE_STORAGECLASS=true replaces class whose mount-options differs",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
				env:     []string{"REPLACE_STORAGECLASS=true"},
			},
		},
		{
			name: "--replace-storageclass replaces class missing mount-options",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immBase,
				args:    []string{"--replace-storageclass"},
			},
		},
		{
			name: "--replace-storageclass replaces class with mount-options the template doesn't set",
			opts: deployOpts{
				state:   "present",
				wantImm: immBase,
				haveImm: immWithOpts,
				args:    []string{"--replace-storageclass"},
			},
		},
		{
			name: "--replace-storageclass takes precedence over REPLACE_STORAGECLASS=false",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
				args:    []string{"--replace-storageclass"},
				env:     []string{"REPLACE_STORAGECLASS=false"},
			},
		},
		{
			name: "class with an annotation that isn't is-default-class gets no default-class warning",
			opts: deployOpts{
				state:            "present",
				wantImm:          immWithOpts,
				haveImm:          immOldOpts,
				haveDefaultClass: "<no value>/<no value>",
				args:             []string{"--replace-storageclass"},
			},
		},
		{
			name: "default class (is-default-class) warns and prints the restore command",
			opts: deployOpts{
				state:            "present",
				wantImm:          immWithOpts,
				haveImm:          immOldOpts,
				haveDefaultClass: "true/<no value>",
				args:             []string{"--replace-storageclass"},
			},
			wantDefaultWarning: true,
		},
		{
			name: "default class (beta is-default-class) warns and prints the restore command",
			opts: deployOpts{
				state:            "present",
				wantImm:          immWithOpts,
				haveImm:          immOldOpts,
				haveDefaultClass: "<no value>/true",
				args:             []string{"--replace-storageclass"},
			},
			wantDefaultWarning: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runDeploy(t, tc.opts)
			r.wantExit(t, 0)
			r.wantCall(t, replaceCall, true)
			r.wantCall(t, dryRunCall, false)
			r.wantCall(t, applyCall, false)
			// Permissions are checked, and the default-class annotation and the
			// current class are read, before the replace deletes the class.
			replaceIdx := strings.Index(r.calls, replaceCall)
			for _, call := range []string{
				"kubectl auth can-i delete storageclass/sc1 --all-namespaces",
				"kubectl auth can-i create storageclass --all-namespaces",
				"is-default-class",
				"kubectl get storageclass -o yaml -- sc1",
			} {
				if idx := strings.Index(r.calls, call); idx == -1 || idx > replaceIdx {
					t.Errorf("%q must run before the replace; calls:\n%s", call, r.calls)
				}
			}
			r.wantManifest(t, "replaced.yaml", renderDefaultSC(t))
			r.wantOutput(t, []string{replacingMsg}, []string{mountOptsWarning, applyErrMsg, replaceErrMsg})
			// The current class is printed to stderr, without the fields that
			// would stop kubectl create from restoring it.
			for _, s := range []string{currentClassMsg, "  name: sc1\n", "mount-options: live-class-opts"} {
				if !strings.Contains(r.stderr, s) {
					t.Errorf("stderr missing %q;\n%s", s, r.stderr)
				}
			}
			for _, s := range []string{"creationTimestamp:", "resourceVersion:", "uid:"} {
				if strings.Contains(r.stderr, s) {
					t.Errorf("stderr unexpectedly contains %q;\n%s", s, r.stderr)
				}
			}
			if got := strings.Contains(r.stderr, defaultClassWarning); got != tc.wantDefaultWarning {
				t.Errorf("default-class warning on stderr = %t, want %t;\n%s", got, tc.wantDefaultWarning, r.stderr)
			}
			if tc.wantDefaultWarning {
				r.wantLine(t, "kubectl annotate storageclass sc1 storageclass.kubernetes.io/is-default-class=true")
			}
		})
	}
}

// TestDeployScriptStorageClassWarnOnly covers runs where only
// parameters.mount-options differs and replacing isn't requested: deploy.sh
// leaves the class unchanged, warns, prints a re-run command and exits 0.
func TestDeployScriptStorageClassWarnOnly(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		opts       deployOpts
		wantLine   string
		notWantOut []string
	}{
		{
			name: "only mount-options differs",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
			},
			wantLine:   defaultRerunLine + " --replace-storageclass",
			notWantOut: []string{"--service-account"},
		},
		{
			name: "existing class missing mount-options",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immBase,
			},
			wantLine: defaultRerunLine + " --replace-storageclass",
		},
		{
			name: "existing class with mount-options the template doesn't set",
			opts: deployOpts{
				state:   "present",
				wantImm: immBase,
				haveImm: immWithOpts,
			},
			wantLine: defaultRerunLine + " --replace-storageclass",
		},
		{
			name: "REPLACE_STORAGECLASS=false still warns",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
				env:     []string{"REPLACE_STORAGECLASS=false"},
			},
			wantLine: defaultRerunLine + " --replace-storageclass",
		},
		{
			name: "warns without a dry run, so a dry run that RBAC would deny isn't reached",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   immOldOpts,
				dryRunRC:  1,
				dryRunOut: rbacErr,
			},
			wantLine:   defaultRerunLine + " --replace-storageclass",
			notWantOut: []string{"cannot patch resource"},
		},
		{
			name: "re-run command uses ./deploy.sh from overlay dir and quotes spaces",
			opts: deployOpts{
				state:             "present",
				wantImm:           strings.ReplaceAll(immWithOpts, "/pool\n", "/my pool\n"),
				haveImm:           strings.ReplaceAll(immOldOpts, "/pool\n", "/my pool\n"),
				noDefaultFlags:    true,
				runFromOverlayDir: true,
				args:              []string{"--project-id", "proj", "--volumepool-location", "us-central1", "--volumepool-name", "my pool", "--storageclass-name", "sc1"},
			},
			wantLine: "./deploy.sh --project-id proj --volumepool-location us-central1 --volumepool-name my\\ pool --storageclass-name sc1 --replace-storageclass",
		},
		{
			name: "re-run command shell-quotes script path with spaces and keeps custom GSA",
			opts: deployOpts{
				state:      "present",
				wantImm:    immWithOpts,
				haveImm:    immOldOpts,
				repoSubdir: "repo with spaces",
				args:       []string{"--service-account", customGSA},
			},
			wantLine: defaultRerunLine + " --service-account " + customGSA + " --replace-storageclass",
		},
		{
			name: "custom service account from env is kept in re-run command",
			opts: deployOpts{
				state:   "present",
				wantImm: immWithOpts,
				haveImm: immOldOpts,
				env:     []string{"GCP_SERVICE_ACCOUNT=" + customGSA},
			},
			wantLine: defaultRerunLine + " --service-account " + customGSA + " --replace-storageclass",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runDeploy(t, tc.opts)
			r.wantExit(t, 0)
			r.wantCall(t, dryRunCall, false)
			r.wantCall(t, applyCall, false)
			r.wantCall(t, "kubectl replace", false)
			r.wantOutput(t,
				[]string{diffWarning, "Current:", "Template:", "--storageclass-name", "when they're next staged on a node", "dedicated single-actor workspaces", "storageclass-shared.yaml.tmpl"},
				append([]string{applyErrMsg, replacingMsg, "kubectl replace"}, tc.notWantOut...))
			// The warning, the differing values, the single-actor caution and
			// what replacing drops go to stderr, not stdout.
			for _, s := range []string{diffWarning, "parameters.mount-options=", "dedicated single-actor workspaces", "storageclass.kubernetes.io/is-default-class", "new PVCs"} {
				if !strings.Contains(r.stderr, s) {
					t.Errorf("stderr missing %q;\n%s", s, r.stderr)
				}
			}
			if strings.Contains(r.stdout, diffWarning) {
				t.Errorf("warning printed to stdout;\n%s", r.stdout)
			}
			r.wantLine(t, tc.wantLine)
		})
	}
}

// TestDeployScriptStorageClassFails covers runs that exit 1 without applying
// the StorageClass.
func TestDeployScriptStorageClassFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts deployOpts
		// wantDryRun is whether deploy.sh runs the server dry run.
		wantDryRun bool
		// wantReplace is whether deploy.sh tries kubectl replace --force.
		wantReplace bool
		wantOut     []string
		notWantOut  []string
	}{
		{
			name: "different volume-pool fails with API error",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   strings.ReplaceAll(immWithOpts, "/pool\n", "/other-pool\n"),
				dryRunRC:  1,
				dryRunOut: paramsErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "updates to parameters are forbidden"},
		},
		{
			name: "different volume-pool and mount-options fails with API error",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   strings.ReplaceAll(immOldOpts, "/pool\n", "/other-pool\n"),
				dryRunRC:  1,
				dryRunOut: declParamsErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "field is immutable"},
		},
		{
			name: "extra parameter key fails with API error",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   immWithOpts + "parameters.extra-key=extra-val\n",
				dryRunRC:  1,
				dryRunOut: paramsErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "updates to parameters are forbidden"},
		},
		{
			name: "different reclaimPolicy fails with API error",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   strings.ReplaceAll(immWithOpts, "Delete", "Retain"),
				dryRunRC:  1,
				dryRunOut: reclaimErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "updates to reclaimPolicy are forbidden"},
		},
		{
			name: "different volumeBindingMode fails with API error",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   strings.ReplaceAll(immWithOpts, "Immediate", "WaitForFirstConsumer"),
				dryRunRC:  1,
				dryRunOut: bindingErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "volumeBindingMode: Invalid value"},
		},
		{
			name: "--replace-storageclass doesn't replace when volume-pool also differs",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   strings.ReplaceAll(immOldOpts, "/pool\n", "/other-pool\n"),
				dryRunRC:  1,
				dryRunOut: paramsErr,
				args:      []string{"--replace-storageclass"},
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "updates to parameters are forbidden"},
			notWantOut: []string{replacingMsg},
		},
		{
			name: "other provisioner fails before dry run",
			opts: deployOpts{
				state:    "present",
				haveProv: "example.com/other",
			},
			wantOut:    []string{provWarning, "example.com/other"},
			notWantOut: []string{"kubectl replace"},
		},
		{
			name: "other provisioner without parameters fails before dry run",
			opts: deployOpts{
				state:    "present",
				haveProv: "kubernetes.io/no-provisioner",
			},
			wantOut:    []string{provWarning, "kubernetes.io/no-provisioner"},
			notWantOut: []string{"kubectl replace"},
		},
		{
			name: "--replace-storageclass doesn't replace a class of another provisioner",
			opts: deployOpts{
				state:    "present",
				haveProv: "example.com/other",
				wantImm:  immWithOpts,
				haveImm:  immOldOpts,
				args:     []string{"--replace-storageclass"},
			},
			wantOut:    []string{provWarning, "example.com/other"},
			notWantOut: []string{replacingMsg},
		},
		{
			name: "RBAC Forbidden dry-run error fails for an identical class",
			opts: deployOpts{
				state:     "present",
				dryRunRC:  1,
				dryRunOut: rbacErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "Forbidden", "cannot patch resource"},
		},
		{
			name: "RBAC Forbidden dry-run error fails for a missing class",
			opts: deployOpts{
				state:     "missing",
				dryRunRC:  1,
				dryRunOut: rbacErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "Forbidden", "cannot patch resource"},
		},
		{
			name: "webhook dry-run error fails",
			opts: deployOpts{
				state:     "present",
				dryRunRC:  1,
				dryRunOut: webhookErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "failed calling webhook"},
		},
		{
			name: "API unavailable dry-run error fails",
			opts: deployOpts{
				state:     "missing",
				dryRunRC:  1,
				dryRunOut: apiDownErr,
			},
			wantDryRun: true,
			wantOut:    []string{applyErrMsg, "connection to the server"},
		},
		{
			name: "failed replace says how to restore the class",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   immOldOpts,
				replaceRC: 1,
				args:      []string{"--replace-storageclass"},
			},
			wantReplace: true,
			wantOut:     []string{replacingMsg, replaceErrMsg, "is forbidden", "restore it from the YAML printed above", "re-run deploy.sh to create it from the template"},
		},
		{
			name: "--replace-storageclass without permission to delete the class leaves it unchanged",
			opts: deployOpts{
				state:      "present",
				wantImm:    immWithOpts,
				haveImm:    immOldOpts,
				canIDelete: "no",
				args:       []string{"--replace-storageclass"},
			},
			wantOut:    []string{permissionErrMsg, "kubectl auth can-i delete storageclass/sc1 --all-namespaces"},
			notWantOut: []string{replacingMsg, currentClassMsg},
		},
		{
			name: "--replace-storageclass when can-i answers no with a reason leaves the class unchanged",
			opts: deployOpts{
				state:      "present",
				wantImm:    immWithOpts,
				haveImm:    immOldOpts,
				canIDelete: "no - RBAC: storageclasses delete isn't allowed",
				args:       []string{"--replace-storageclass"},
			},
			wantOut:    []string{permissionErrMsg},
			notWantOut: []string{replacingMsg, currentClassMsg},
		},
		{
			name: "--replace-storageclass when the can-i check itself fails leaves the class unchanged",
			opts: deployOpts{
				state:      "present",
				wantImm:    immWithOpts,
				haveImm:    immOldOpts,
				canICreate: "error",
				args:       []string{"--replace-storageclass"},
			},
			wantOut:    []string{permissionErrMsg},
			notWantOut: []string{replacingMsg, currentClassMsg},
		},
		{
			name: "--replace-storageclass stops before replacing if the current class can't be printed",
			opts: deployOpts{
				state:     "present",
				wantImm:   immWithOpts,
				haveImm:   immOldOpts,
				getYAMLRC: 1,
				args:      []string{"--replace-storageclass"},
			},
			wantOut:    []string{currentClassMsg, "unable to return a response"},
			notWantOut: []string{replacingMsg},
		},
		{
			name: "--replace-storageclass without permission to create StorageClasses leaves the class unchanged",
			opts: deployOpts{
				state:      "present",
				wantImm:    immWithOpts,
				haveImm:    immOldOpts,
				canICreate: "no",
				args:       []string{"--replace-storageclass"},
			},
			wantOut:    []string{permissionErrMsg},
			notWantOut: []string{replacingMsg, currentClassMsg},
		},
		{
			name: "kubectl get error stops the script",
			opts: deployOpts{state: "error"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runDeploy(t, tc.opts)
			r.wantExit(t, 1)
			r.wantCall(t, applyCall, false)
			r.wantCall(t, dryRunCall, tc.wantDryRun)
			r.wantCall(t, replaceCall, tc.wantReplace)
			if tc.wantDryRun {
				r.wantManifest(t, "dryrun.yaml", renderDefaultSC(t))
			}
			if tc.wantReplace {
				r.wantManifest(t, "replaced.yaml", renderDefaultSC(t))
			}
			r.wantOutput(t, tc.wantOut, append([]string{diffWarning}, tc.notWantOut...))
		})
	}
}

// TestDeployScriptRejectsInvalidReplaceValue checks that REPLACE_STORAGECLASS
// values other than true or false stop deploy.sh before it changes anything.
func TestDeployScriptRejectsInvalidReplaceValue(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"yes", "1", "TRUE"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			r := runDeploy(t, deployOpts{
				state:              "present",
				wantImm:            immWithOpts,
				haveImm:            immOldOpts,
				env:                []string{"REPLACE_STORAGECLASS=" + value},
				exitsBeforeOverlay: true,
			})
			r.wantExit(t, 1)
			if r.calls != "" {
				t.Errorf("deploy.sh ran kubectl before rejecting the value; calls:\n%s", r.calls)
			}
			r.wantOutput(t, []string{replaceValueErrMsg, "'" + value + "'"}, nil)
		})
	}
}

// TestDeployScriptDefaultClassTemplate renders deploy.sh's
// SC_DEFAULT_CLASS_TEMPLATE against StorageClass objects with kubectl's
// missingkey=default semantics.
func TestDeployScriptDefaultClassTemplate(t *testing.T) {
	script, err := os.ReadFile(filepath.Join("..", "..", "..", "..", deployScriptRel))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*SC_DEFAULT_CLASS_TEMPLATE='([^']*)'$`).FindSubmatch(script)
	if m == nil {
		t.Fatal("SC_DEFAULT_CLASS_TEMPLATE not found in deploy.sh")
	}
	tmpl, err := template.New("default").Option("missingkey=default").Parse(string(m[1]))
	if err != nil {
		t.Fatalf("SC_DEFAULT_CLASS_TEMPLATE doesn't parse: %v", err)
	}
	for _, tc := range []struct{ name, annotations, want string }{
		{"no annotations", "", ""},
		{"other annotation", "  annotations:\n    example.com/owner: team-a\n", "<no value>/<no value>"},
		{"default class", "  annotations:\n    storageclass.kubernetes.io/is-default-class: \"true\"\n", "true/<no value>"},
		{"beta default class", "  annotations:\n    storageclass.beta.kubernetes.io/is-default-class: \"true\"\n", "<no value>/true"},
		{"not default", "  annotations:\n    storageclass.kubernetes.io/is-default-class: \"false\"\n", "false/<no value>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]interface{}
			sc := "apiVersion: storage.k8s.io/v1\nkind: StorageClass\nmetadata:\n  name: sc1\n" + tc.annotations + "provisioner: filestore.csi.storage.gke.io\n"
			if err := yaml.Unmarshal([]byte(sc), &obj); err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := tmpl.Execute(&got, obj); err != nil {
				t.Fatalf("SC_DEFAULT_CLASS_TEMPLATE failed: %v", err)
			}
			if got.String() != tc.want {
				t.Errorf("got %q, want %q", got.String(), tc.want)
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

// TestDeployScriptNodeFirstRollout checks that on a cluster that already runs
// the node DaemonSet, deploy.sh rolls it out to every node before it applies
// the whole overlay (which updates the controller with
// --feature-volume-pool-warm=true), that it skips this on a new cluster, and
// that it leaves the controller unchanged when it can't check for the
// DaemonSet or the rollout doesn't finish.
func TestDeployScriptNodeFirstRollout(t *testing.T) {
	t.Parallel()
	const rolloutCall = "kubectl -n gcp-filestore-csi-driver rollout status daemonset/gcp-filestore-csi-node --timeout="
	type testCase struct {
		name string
		opts deployOpts
		// wantNodeFirst is whether deploy.sh applies the node DaemonSet and
		// waits for its rollout before the whole overlay.
		wantNodeFirst bool
		wantTimeout   string
		wantExit      int
		wantOut       []string
		notWantOut    []string
		// wantNoCalls is set when deploy.sh must exit before any kubectl call.
		wantNoCalls bool
	}
	tests := []testCase{
		{
			name:       "new cluster applies the whole overlay without waiting for nodes",
			opts:       deployOpts{state: "missing"},
			wantOut:    []string{"Applying Substrate Filestore CSI Driver Overlay via Kustomize"},
			notWantOut: []string{"Updating the node DaemonSet"},
		},
		{
			name:          "existing cluster rolls out the node DaemonSet before the controller",
			opts:          deployOpts{state: "missing", nodeDS: "present"},
			wantNodeFirst: true,
			wantTimeout:   "30m",
			wantOut:       []string{"Updating the node DaemonSet on every node before the controller", "Waiting up to 30m", "successfully rolled out"},
		},
		{
			name:          "NODE_ROLLOUT_TIMEOUT sets the rollout timeout",
			opts:          deployOpts{state: "missing", nodeDS: "present", env: []string{"NODE_ROLLOUT_TIMEOUT=45m"}},
			wantNodeFirst: true,
			wantTimeout:   "45m",
			wantOut:       []string{"Waiting up to 45m"},
		},
		{
			name:          "unfinished node rollout leaves the controller unchanged",
			opts:          deployOpts{state: "missing", nodeDS: "present", rolloutRC: 1, exitsBeforeOverlay: true},
			wantNodeFirst: true,
			wantTimeout:   "30m",
			wantExit:      1,
			wantOut:       []string{"The node DaemonSet rollout didn't finish, so the controller was left unchanged", "timed out waiting for the condition"},
		},
		{
			name:       "failed DaemonSet check applies nothing",
			opts:       deployOpts{state: "missing", nodeDS: "error", exitsBeforeOverlay: true},
			wantExit:   1,
			wantOut:    []string{"Couldn't check for DaemonSet gcp-filestore-csi-driver/gcp-filestore-csi-node, so the overlay was not applied"},
			notWantOut: []string{"Updating the node DaemonSet"},
		},
		{
			name:       "failed node-first apply leaves the controller unchanged",
			opts:       deployOpts{state: "missing", nodeDS: "present", nodeApplyRC: 1, exitsBeforeOverlay: true},
			wantExit:   1,
			wantOut:    []string{"Updating the node DaemonSet", "the server is currently unable to handle the request", "Couldn't apply the node DaemonSet, so the controller was left unchanged"},
			notWantOut: []string{"Waiting up to", "Applying Substrate CSIDriverConfig CRD"},
		},
		{
			name:          "compound NODE_ROLLOUT_TIMEOUT is accepted",
			opts:          deployOpts{state: "missing", nodeDS: "present", env: []string{"NODE_ROLLOUT_TIMEOUT=1h30m"}},
			wantNodeFirst: true,
			wantTimeout:   "1h30m",
		},
		{
			name:          "NODE_ROLLOUT_TIMEOUT with a zero part is accepted",
			opts:          deployOpts{state: "missing", nodeDS: "present", env: []string{"NODE_ROLLOUT_TIMEOUT=1h0m30s"}},
			wantNodeFirst: true,
			wantTimeout:   "1h0m30s",
		},
	}
	// Invalid NODE_ROLLOUT_TIMEOUT values are rejected before any kubectl call.
	for _, value := range []string{"30", "0m", "0h0m", "-5m", "+5m", "1.5m", "30d", "10ms", "1ns", "30m1h", "123456h", "3000000h", " 30m"} {
		tests = append(tests, testCase{
			name:        fmt.Sprintf("NODE_ROLLOUT_TIMEOUT=%q is rejected before any change", value),
			opts:        deployOpts{nodeDS: "present", env: []string{"NODE_ROLLOUT_TIMEOUT=" + value}, exitsBeforeOverlay: true},
			wantExit:    1,
			wantOut:     []string{"NODE_ROLLOUT_TIMEOUT must be a non-zero duration in hours, minutes and seconds", "not '" + value + "'"},
			notWantOut:  []string{"Updating the node DaemonSet", "Configuring Service Account"},
			wantNoCalls: true,
		})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runDeploy(t, tc.opts)
			r.wantExit(t, tc.wantExit)
			r.wantOutput(t, tc.wantOut, tc.notWantOut)
			nodeApply, rollout, fullApply := r.callIndex(nodeFirstApply), r.callIndex(nodeRolloutStatus), r.callIndex(fullOverlayApply)
			if tc.wantNoCalls && r.calls != "" {
				t.Errorf("deploy.sh ran kubectl before rejecting NODE_ROLLOUT_TIMEOUT; calls:\n%s", r.calls)
			}
			if tc.opts.nodeApplyRC != 0 && nodeApply < 0 {
				t.Errorf("node-first apply not attempted; calls:\n%s", r.calls)
			}
			if !tc.wantNodeFirst {
				// A failed node-first apply is attempted but must stop the run.
				if rollout >= 0 || (nodeApply >= 0 && tc.opts.nodeApplyRC == 0) {
					t.Errorf("node-first calls made (apply at %d, rollout at %d), want none; calls:\n%s", nodeApply, rollout, r.calls)
				}
				return
			}
			if nodeApply < 0 || rollout < nodeApply {
				t.Fatalf("want node DaemonSet apply then rollout status (apply at %d, rollout at %d); calls:\n%s", nodeApply, rollout, r.calls)
			}
			if fullApply >= 0 && fullApply < rollout {
				t.Errorf("whole overlay applied at call %d, before the node rollout at %d; calls:\n%s", fullApply, rollout, r.calls)
			}
			r.wantCall(t, rolloutCall+tc.wantTimeout+"\n", true)
		})
	}
}
