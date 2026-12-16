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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const rollbackScriptFile = "rollback_ip_acls.sh"

// TestRollbackIpAclsScript validates rollback_ip_acls.sh syntax (bash and zsh
// if present), strict CLI argument/range/volume/endpoint validation with
// expected stderr assertions, default dry-run + --yes apply, two-phase
// WARM/COLD preflight aborting with exit 2 and 0 PATCHes in both dry-run and
// --yes modes, --volumes direct GETs (0 LISTs) scoping around WARM/COLD
// volumes in a shared pool, paginated LIST, failed PATCH handling, unexpected
// resource name rejection, cyclic pagination detection, malformed token
// rejection, and passing the auth token only via curl stdin (-K -).
func TestRollbackIpAclsScript(t *testing.T) {
	info, err := os.Stat(rollbackScriptFile)
	if err != nil {
		t.Fatalf("stat %s: %v", rollbackScriptFile, err)
	}
	if info.Mode()&0111 == 0 {
		t.Errorf("%s mode = %v, want executable bit set", rollbackScriptFile, info.Mode())
	}

	t.Run("bash_syntax", func(t *testing.T) {
		if out, err := exec.Command("bash", "-n", rollbackScriptFile).CombinedOutput(); err != nil {
			t.Fatalf("bash -n %s failed: %v\n%s", rollbackScriptFile, err, out)
		}
	})

	t.Run("zsh_syntax", func(t *testing.T) {
		zshPath, err := exec.LookPath("zsh")
		if err != nil {
			t.Skip("zsh not found on PATH")
		}
		if out, err := exec.Command(zshPath, "-n", rollbackScriptFile).CombinedOutput(); err != nil {
			t.Fatalf("zsh -n %s failed: %v\n%s", rollbackScriptFile, err, out)
		}
	})

	t.Run("help_and_validation", func(t *testing.T) {
		out, err := exec.Command("bash", rollbackScriptFile, "--help").CombinedOutput()
		if err != nil {
			t.Fatalf("--help failed: %v\n%s", err, out)
		}
		for _, want := range []string{"--ranges", "--volumes", "--yes", "--dry-run", "--feature-volume-pool-warm"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("--help output missing %q:\n%s", want, out)
			}
		}
		sixtyFiveRanges := make([]string, 65)
		for i := range sixtyFiveRanges {
			sixtyFiveRanges[i] = "10.0.0." + strconv.Itoa(i+1)
		}
		baseArgs := func(extra ...string) []string {
			return append([]string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/8"}, extra...)
		}
		for _, tc := range []struct {
			name    string
			args    []string
			wantErr string
		}{
			{name: "no args", args: nil, wantErr: "--project, --location, --pool, and --ranges are required"},
			{name: "missing pool", args: []string{"--project", "p1", "--location", "us-central1", "--ranges", "10.0.0.0/8"}, wantErr: "--project, --location, --pool, and --ranges are required"},
			{name: "missing ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1"}, wantErr: "--project, --location, --pool, and --ranges are required"},
			{name: "yes and dry-run together", args: baseArgs("--yes", "--dry-run"), wantErr: "--yes and --dry-run cannot be used together"},
			{name: "removed fail-on-skipped option", args: baseArgs("--fail-on-skipped"), wantErr: "Unknown option: --fail-on-skipped"},
			{name: "unknown option", args: baseArgs("--bogus"), wantErr: "Unknown option: --bogus"},
			{name: "slash in project", args: []string{"--project", "p1/bad", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/8"}, wantErr: "invalid project: p1/bad"},
			{name: "dotdot in project", args: []string{"--project", "..", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/8"}, wantErr: "invalid project: .."},
			{name: "uppercase in location", args: []string{"--project", "p1", "--location", "US-CENTRAL1", "--pool", "pool1", "--ranges", "10.0.0.0/8"}, wantErr: "invalid location: US-CENTRAL1"},
			{name: "leading dash in pool", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "-pool1", "--ranges", "10.0.0.0/8"}, wantErr: "invalid pool: -pool1"},
			{name: "ftp endpoint", args: baseArgs("--endpoint", "ftp://example.com"), wantErr: "--endpoint must use https://"},
			{name: "non-loopback http endpoint", args: baseArgs("--endpoint", "http://file.googleapis.com"), wantErr: "--endpoint must use https://"},
			{name: "userinfo in https endpoint", args: baseArgs("--endpoint", "https://file.googleapis.com@evil.example"), wantErr: "--endpoint must not contain userinfo"},
			{name: "query in endpoint", args: baseArgs("--endpoint", "https://file.googleapis.com?foo=bar"), wantErr: "--endpoint must not contain userinfo"},
			{name: "fragment in endpoint", args: baseArgs("--endpoint", "https://file.googleapis.com#frag"), wantErr: "--endpoint must not contain userinfo"},
			{name: "whitespace in endpoint", args: baseArgs("--endpoint", "https://file.googleapis.com /bad"), wantErr: "--endpoint must not contain userinfo"},
			{name: "invalid IPv4 octet in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.256/24"}, wantErr: "invalid IPv4 address or CIDR in --ranges: 10.0.0.256/24"},
			{name: "invalid CIDR prefix in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/33"}, wantErr: "invalid IPv4 address or CIDR in --ranges: 10.0.0.0/33"},
			{name: "leading zero octet in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "010.0.0.1"}, wantErr: "invalid IPv4 address or CIDR in --ranges: 010.0.0.1"},
			{name: "non-IPv4 string in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "not-an-ip"}, wantErr: "invalid IPv4 address or CIDR in --ranges: not-an-ip"},
			{name: "trailing comma in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/8,"}, wantErr: "--ranges contains an empty entry"},
			{name: "newline in ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", "10.0.0.0/8\n10.1.0.0/16"}, wantErr: "--ranges must not contain newlines"},
			{name: "more than 64 ranges", args: []string{"--project", "p1", "--location", "us-central1", "--pool", "pool1", "--ranges", strings.Join(sixtyFiveRanges, ",")}, wantErr: "at most 64"},
			{name: "volumes empty element", args: baseArgs("--volumes", "vol-a,,vol-b"), wantErr: "--volumes contains an empty entry"},
			{name: "volumes newline", args: baseArgs("--volumes", "vol-a\nvol-b"), wantErr: "--volumes must not contain newlines"},
			{name: "volumes leading digit", args: baseArgs("--volumes", "1vol"), wantErr: "invalid volume ID in --volumes: 1vol"},
			{name: "volumes uppercase", args: baseArgs("--volumes", "Vol-1"), wantErr: "invalid volume ID in --volumes: Vol-1"},
			{name: "volumes trailing dash", args: baseArgs("--volumes", "vol-"), wantErr: "invalid volume ID in --volumes: vol-"},
			{name: "volumes dotdot", args: baseArgs("--volumes", ".."), wantErr: "invalid volume ID in --volumes: .."},
			{name: "volumes slash", args: baseArgs("--volumes", "vol-a/vol-b"), wantErr: "invalid volume ID in --volumes: vol-a/vol-b"},
			{name: "volumes too long", args: baseArgs("--volumes", "a"+strings.Repeat("b", 63)), wantErr: "invalid volume ID in --volumes:"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := exec.Command("bash", append([]string{rollbackScriptFile}, tc.args...)...).CombinedOutput()
				if err == nil {
					t.Fatalf("expected error for args %v, got exit 0:\n%s", tc.args, out)
				}
				if !strings.Contains(string(out), tc.wantErr) {
					t.Errorf("stderr = %q, want substring %q", string(out), tc.wantErr)
				}
			})
		}
	})

	if _, err := exec.LookPath("jq"); err != nil {
		if os.Getenv("CI") != "" || os.Getenv("PROW_JOB_ID") != "" {
			t.Fatalf("jq is required in CI/Prow to test %s: %v", rollbackScriptFile, err)
		}
		t.Skip("jq not found on PATH")
	}

	const (
		stubGcloudScript = `#!/usr/bin/env bash
set -euo pipefail
if [[ -n "${STUB_TOKEN_OVERRIDE+x}" ]]; then
  printf '%s\n' "${STUB_TOKEN_OVERRIDE}"
  exit 0
fi
count_file="${STUB_DIR}/gcloud_count"
n=0
if [[ -f "${count_file}" ]]; then
  n="$(cat "${count_file}")"
fi
n=$((n + 1))
printf '%s' "${n}" > "${count_file}"
printf 'fake-token-%s\n' "${n}"
`
		stubCurlScript = `#!/usr/bin/env bash
set -euo pipefail
stdin_data="$(cat)"
printf '%s\n' "$*" >> "${STUB_DIR}/curl_args"
printf '%s\n' "${stdin_data}" >> "${STUB_DIR}/curl_stdin"
if [[ "$*" == *"fake-token"* ]]; then
  echo "auth token leaked into curl command-line arguments: $*" >&2
  exit 99
fi
if [[ "${stdin_data}" != *'header = "Authorization: Bearer fake-token-'* ]]; then
  echo "missing Authorization header on curl stdin: ${stdin_data}" >&2
  exit 98
fi
if [[ " $* " != *" -g "* || " $* " != *" -- "* ]]; then
  echo "expected -g and -- flags in curl invocation: $*" >&2
  exit 97
fi
if [[ " $* " != *" --connect-timeout 15 "* || " $* " != *" --max-time 60 "* ]]; then
  echo "expected curl timeout flags in invocation: $*" >&2
  exit 96
fi
if [[ "$*" == *"-X PATCH"* ]]; then
  printf '%s\n' "$*" >> "${STUB_DIR}/patch_calls"
  if [[ -n "${STUB_HTTP_ERR_VOL:-}" && "$*" == *"${STUB_HTTP_ERR_VOL}"* ]]; then
    printf '{"error":{"code":400,"message":"Volume Freeze and Thaw APIs are not enabled","status":"FAILED_PRECONDITION"}}\n400'
    exit 0
  fi
  if [[ -n "${STUB_FAIL_VOL:-}" && "$*" == *"${STUB_FAIL_VOL}"* ]]; then
    echo "simulated PATCH failure for ${STUB_FAIL_VOL}" >&2
    exit 22
  fi
  printf '{}\n200'
  exit 0
fi
last_arg="${@: -1}"
if [[ "${last_arg}" == */volumes/* ]]; then
  printf '%s\n' "${last_arg}" >> "${STUB_DIR}/get_calls"
  vol_id="${last_arg##*/}"
  vol_file="${STUB_DIR}/vol_${vol_id}.json"
  if [[ -f "${vol_file}" ]]; then
    cat "${vol_file}"
    printf '\n200'
    exit 0
  fi
  printf '{"error":{"code":404,"message":"Volume %s not found","status":"NOT_FOUND"}}\n404' "${vol_id}"
  exit 0
fi
printf '%s\n' "$*" >> "${STUB_DIR}/list_calls"
if [[ "$*" != *"pageSize=100"* ]]; then
  echo "expected pageSize=100 on list call: $*" >&2
  exit 95
fi
if [[ -n "${STUB_LIST_HTTP_ERR:-}" ]]; then
  printf '{"error":{"code":403,"message":"caller does not have permission","status":"PERMISSION_DENIED"}}\n403'
  exit 0
fi
if [[ -n "${STUB_LIST_FILE:-}" ]]; then
  cat "${STUB_LIST_FILE}"
  printf '\n200'
elif [[ -n "${STUB_CYCLE_2PAGE:-}" ]]; then
  if [[ "$*" == *"pageToken=tok-a"* ]]; then
    printf '{"volumes": [], "nextPageToken": "tok-b"}\n200'
  elif [[ "$*" == *"pageToken=tok-b"* ]]; then
    printf '{"volumes": [], "nextPageToken": "tok-a"}\n200'
  else
    printf '{"volumes": [{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}}], "nextPageToken": "tok-a"}\n200'
  fi
elif [[ "$*" == *"pageToken=page-2"* ]]; then
  if [[ -n "${STUB_LIST_PAGE2_HTTP_ERR:-}" ]]; then
    printf '{"error":{"code":500,"message":"internal backend error","status":"INTERNAL"}}\n500'
    exit 0
  fi
  cat "${STUB_DIR}/${STUB_PAGE2_FILE:-page2.json}"
  printf '\n200'
else
  cat "${STUB_DIR}/${STUB_PAGE1_FILE:-page1.json}"
  printf '\n200'
fi
`
	)

	page1 := `{
  "volumes": [
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-creating", "state": "CREATING"},
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-no-mp", "state": "HOT"},
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-no-mountname", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.5"}}
  ],
  "nextPageToken": "page-2"
}`
	page2 := `{
  "volumes": [
    {"name": "projects/123456789/locations/us-central1/volumePools/pool1/volumes/vol-unspec-2", "state": "STATE_UNSPECIFIED", "mountPoint": {"ipAddress": "10.0.0.3", "mountName": "vol_unspec_2"}},
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-null-3", "mountPoint": {"ipAddress": "10.0.0.4", "mountName": "vol_null_3"}}
  ]
}`
	page2WithWarm := `{
  "volumes": [
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-warm-p2", "state": "WARM"}
  ]
}`
	page2WithCold := `{
  "volumes": [
    {"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-cold-p2", "state": "COLD", "mountPoint": {"ipAddress": "10.0.0.9", "mountName": "vol_cold"}}
  ]
}`

	setupStubs := func(t *testing.T) (binDir, stubDir string) {
		t.Helper()
		binDir = t.TempDir()
		stubDir = t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "gcloud"), []byte(stubGcloudScript), 0755); err != nil {
			t.Fatalf("write stub gcloud: %v", err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(stubCurlScript), 0755); err != nil {
			t.Fatalf("write stub curl: %v", err)
		}
		for name, content := range map[string]string{
			"page1.json":            page1,
			"page2.json":            page2,
			"page2_warm.json":       page2WithWarm,
			"page2_cold.json":       page2WithCold,
			"vol_vol-hot-1.json":    `{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}}`,
			"vol_vol-unspec-2.json": `{"name": "projects/123456789/locations/us-central1/volumePools/pool1/volumes/vol-unspec-2", "state": "STATE_UNSPECIFIED", "mountPoint": {"ipAddress": "10.0.0.3", "mountName": "vol_unspec_2"}}`,
			"vol_vol-no-mp.json":    `{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-no-mp", "state": "HOT"}`,
			"vol_vol-warm.json":     `{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-warm", "state": "WARM"}`,
			"vol_vol-cold.json":     `{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-cold", "state": "COLD"}`,
		} {
			if err := os.WriteFile(filepath.Join(stubDir, name), []byte(content), 0644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		return binDir, stubDir
	}

	runScriptStreams := func(t *testing.T, binDir, stubDir string, extraEnv, args []string) (stdout, stderr string, exitCode int, err error) {
		t.Helper()
		cmd := exec.Command("bash", append([]string{rollbackScriptFile}, args...)...)
		env := append(os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"STUB_DIR="+stubDir,
		)
		env = append(env, extraEnv...)
		cmd.Env = env
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		if err == nil {
			return outBuf.String(), errBuf.String(), 0, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return outBuf.String(), errBuf.String(), ee.ExitCode(), err
		}
		return outBuf.String(), errBuf.String(), -1, err
	}

	runScript := func(t *testing.T, binDir, stubDir string, extraEnv, args []string) (string, int, error) {
		t.Helper()
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, extraEnv, args)
		return stdout + stderr, code, err
	}

	t.Run("static_bash32_empty_array_guards", func(t *testing.T) {
		data, err := os.ReadFile(rollbackScriptFile)
		if err != nil {
			t.Fatalf("read %s: %v", rollbackScriptFile, err)
		}
		lines := strings.Split(string(data), "\n")
		for _, arr := range []string{"WARM_COLD_VOLS", "TARGET_VOLS", "SKIPPED_VOLS", "INVALID_VOLS", "PARSED_VOLUMES"} {
			needle := `"${` + arr + `[@]}"`
			guard := `"${#` + arr + `[@]}" -gt 0`
			var ifStack []bool
			foundExpansion := false
			for i, rawLine := range lines {
				line := strings.TrimSpace(rawLine)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if strings.HasPrefix(line, "if ") && !strings.HasSuffix(line, "; fi") {
					ifStack = append(ifStack, strings.Contains(line, guard))
				} else if strings.HasPrefix(line, "elif ") || line == "else" {
					if len(ifStack) > 0 {
						ifStack[len(ifStack)-1] = strings.Contains(line, guard)
					}
				} else if line == "fi" {
					if len(ifStack) > 0 {
						ifStack = ifStack[:len(ifStack)-1]
					}
				}
				if strings.Contains(line, needle) {
					foundExpansion = true
					guarded := false
					for _, g := range ifStack {
						if g {
							guarded = true
							break
						}
					}
					if !guarded {
						t.Errorf("%s:%d expands %s without an enclosing %s guard (unsafe in Bash < 4.4 with set -u)", rollbackScriptFile, i+1, needle, guard)
					}
				}
			}
			if !foundExpansion {
				t.Errorf("%s: expected to find at least one expansion of %s", rollbackScriptFile, needle)
			}
		}
	})

	t.Run("static_jq16_compatible_vol_record_jq", func(t *testing.T) {
		data, err := os.ReadFile(rollbackScriptFile)
		if err != nil {
			t.Fatalf("read %s: %v", rollbackScriptFile, err)
		}
		found := false
		for i, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if strings.HasPrefix(line, "VOL_RECORD_JQ=") {
				found = true
				if strings.Contains(line, "contains(") {
					t.Errorf("%s:%d: VOL_RECORD_JQ must not use contains( (breaks on jq <= 1.6 with NUL); use explode | any(...)", rollbackScriptFile, i+1)
				}
			}
		}
		if !found {
			t.Errorf("%s: expected VOL_RECORD_JQ definition", rollbackScriptFile)
		}
	})

	t.Run("preflight_aborts_exit_2_with_zero_patches_on_warm_or_cold_on_page_2", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			page2File string
			wantVol   string
			wantState string
		}{
			{name: "warm_on_page_2", page2File: "page2_warm.json", wantVol: "vol-warm-p2", wantState: "WARM"},
			{name: "cold_on_page_2", page2File: "page2_cold.json", wantVol: "vol-cold-p2", wantState: "COLD"},
		} {
			for _, applyMode := range []struct {
				name string
				args []string
			}{
				{name: "dry_run", args: nil},
				{name: "yes", args: []string{"--yes"}},
			} {
				t.Run(tc.name+"/"+applyMode.name, func(t *testing.T) {
					binDir, stubDir := setupStubs(t)
					args := append([]string{
						"--project", "p1",
						"--location", "us-central1",
						"--pool", "pool1",
						"--ranges", "10.128.0.0/20",
					}, applyMode.args...)
					out, code, err := runScript(t, binDir, stubDir, []string{"STUB_PAGE2_FILE=" + tc.page2File}, args)
					if err == nil || code != 2 {
						t.Fatalf("exit code = %d (err=%v), want 2:\n%s", code, err, out)
					}
					if !strings.Contains(out, tc.wantVol) || !strings.Contains(out, tc.wantState) {
						t.Errorf("stderr missing %s (%s):\n%s", tc.wantVol, tc.wantState, out)
					}
					if !strings.Contains(out, "--volumes") {
						t.Errorf("stderr missing --volumes guidance for shared pools:\n%s", out)
					}
					if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
						data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
						t.Errorf("preflight abort unexpectedly sent PATCH calls (page-1 HOT volume must not be patched):\n%s", data)
					}
				})
			}
		}
	})

	t.Run("healthy_pool_with_zero_skipped_volumes_succeeds_in_dry_run_and_yes", func(t *testing.T) {
		healthyJSON := `{"volumes": [
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-2", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_hot_2"}}
		]}`
		for _, tc := range []struct {
			name        string
			extraArgs   []string
			wantPatches int
		}{
			{name: "dry_run", extraArgs: nil, wantPatches: 0},
			{name: "yes", extraArgs: []string{"--yes"}, wantPatches: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				binDir, stubDir := setupStubs(t)
				listFile := filepath.Join(stubDir, "healthy.json")
				if err := os.WriteFile(listFile, []byte(healthyJSON), 0644); err != nil {
					t.Fatalf("write healthy.json: %v", err)
				}
				args := append([]string{
					"--project", "p1",
					"--location", "us-central1",
					"--pool", "pool1",
					"--ranges", "10.128.0.0/20",
				}, tc.extraArgs...)
				stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + listFile}, args)
				if err != nil || code != 0 {
					t.Fatalf("healthy pool %s failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", tc.name, code, err, stdout, stderr)
				}
				if strings.Contains(stderr, "Warning: skipping") {
					t.Errorf("healthy pool unexpectedly warned about skipped volumes:\n%s", stderr)
				}
				if tc.wantPatches == 0 {
					if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
						data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
						t.Errorf("dry-run unexpectedly sent PATCH calls:\n%s", data)
					}
					if !strings.Contains(stdout, "Dry-run complete") {
						t.Errorf("dry-run missing completion line:\n%s", stdout)
					}
				} else {
					patchBytes, err := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
					if err != nil {
						t.Fatalf("read patch_calls: %v", err)
					}
					patches := strings.Split(strings.TrimSpace(string(patchBytes)), "\n")
					if len(patches) != tc.wantPatches {
						t.Errorf("got %d PATCH calls, want %d:\n%s", len(patches), tc.wantPatches, patchBytes)
					}
				}
			})
		}
	})

	t.Run("volumes_targets_only_hot_volumes_on_pool_with_warm_and_cold", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		// Pool LIST would return WARM/COLD volumes if called, but --volumes
		// uses direct GETs and never calls LIST.
		out, code, err := runScript(t, binDir, stubDir, []string{"STUB_PAGE2_FILE=page2_cold.json"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
			"--volumes", "vol-hot-1, vol-unspec-2, vol-hot-1",
			"--yes",
		})
		if err != nil || code != 0 {
			t.Fatalf("--volumes --yes failed (code=%d, err=%v):\n%s", code, err, out)
		}
		if _, statErr := os.Stat(filepath.Join(stubDir, "list_calls")); !os.IsNotExist(statErr) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "list_calls"))
			t.Errorf("--volumes unexpectedly issued LIST calls:\n%s", data)
		}
		getBytes, err := os.ReadFile(filepath.Join(stubDir, "get_calls"))
		if err != nil {
			t.Fatalf("read get_calls: %v", err)
		}
		gets := strings.Split(strings.TrimSpace(string(getBytes)), "\n")
		if len(gets) != 2 {
			t.Fatalf("got %d GET calls, want 2 (deduplicated):\n%s", len(gets), getBytes)
		}
		patchBytes, err := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
		if err != nil {
			t.Fatalf("read patch_calls: %v", err)
		}
		patches := strings.Split(strings.TrimSpace(string(patchBytes)), "\n")
		if len(patches) != 2 || !strings.Contains(patches[0], "/volumes/vol-hot-1?") || !strings.Contains(patches[1], "/volumes/vol-unspec-2?") {
			t.Errorf("PATCH calls mismatch:\n%s", patchBytes)
		}
	})

	t.Run("volumes_aborts_exit_2_with_zero_patches_when_targeted_volume_is_warm_or_cold", func(t *testing.T) {
		for _, target := range []string{"vol-warm", "vol-cold"} {
			t.Run(target, func(t *testing.T) {
				binDir, stubDir := setupStubs(t)
				out, code, err := runScript(t, binDir, stubDir, nil, []string{
					"--project", "p1",
					"--location", "us-central1",
					"--pool", "pool1",
					"--ranges", "10.128.0.0/20",
					"--volumes", "vol-hot-1," + target,
					"--yes",
				})
				if err == nil || code != 2 {
					t.Fatalf("exit code = %d (err=%v), want 2:\n%s", code, err, out)
				}
				if !strings.Contains(out, target) {
					t.Errorf("stderr missing %s:\n%s", target, out)
				}
				if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
					data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
					t.Errorf("unexpected PATCH sent before preflight abort:\n%s", data)
				}
			})
		}
	})

	t.Run("warm_cold_exit_2_takes_precedence_over_malformed_name_with_zero_patches", func(t *testing.T) {
		mixedJSON := `{"volumes": [
			{"name": "projects/other-project/locations/us-central1/volumePools/pool1/volumes/vol-bad", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_bad"}},
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-warm", "state": "WARM"}
		]}`
		for _, mode := range []struct {
			name string
			args []string
		}{
			{name: "dry_run", args: nil},
			{name: "yes", args: []string{"--yes"}},
		} {
			t.Run(mode.name, func(t *testing.T) {
				binDir, stubDir := setupStubs(t)
				mixedList := filepath.Join(stubDir, "mixed_warm_bad.json")
				if err := os.WriteFile(mixedList, []byte(mixedJSON), 0644); err != nil {
					t.Fatalf("write mixed_warm_bad.json: %v", err)
				}
				args := append([]string{
					"--project", "p1",
					"--location", "us-central1",
					"--pool", "pool1",
					"--ranges", "10.128.0.0/20",
				}, mode.args...)
				stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + mixedList}, args)
				if err == nil || code != 2 {
					t.Fatalf("exit code = %d (err=%v), want 2\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
				}
				if !strings.Contains(stderr, "WARM") || !strings.Contains(stderr, "vol-warm") {
					t.Errorf("stderr missing WARM / vol-warm details:\n%s", stderr)
				}
				if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
					data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
					t.Errorf("mixed WARM+malformed list unexpectedly sent PATCH calls:\n%s", data)
				}
			})
		}
	})
	t.Run("default_dry_run_sends_zero_patches_and_prints_hint", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, code, err := runScript(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
		})
		if err != nil || code != 0 {
			t.Fatalf("default dry-run failed (code=%d, err=%v):\n%s", code, err, out)
		}
		if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("default dry-run unexpectedly sent PATCH calls:\n%s", data)
		}
		for _, wantVol := range []string{"vol-hot-1", "vol-unspec-2", "vol-null-3"} {
			if !strings.Contains(out, "[DRY-RUN] Would restore the IP ACLs of ") || !strings.Contains(out, "/volumes/"+wantVol) {
				t.Errorf("default dry-run output missing %s:\n%s", wantVol, out)
			}
		}
		for _, skipped := range []string{"vol-creating", "vol-no-mp", "vol-no-mountname"} {
			if !strings.Contains(out, "Warning: skipping non-mountable volume") || !strings.Contains(out, skipped) {
				t.Errorf("default dry-run output missing skip warning for %s:\n%s", skipped, out)
			}
		}
		if !strings.Contains(out, "Re-run with --yes to apply.") {
			t.Errorf("default dry-run output missing --yes hint:\n%s", out)
		}
	})

	t.Run("explicit_dry_run_allows_loopback_http", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--endpoint", "http://127.0.0.1:8080",
			"--ranges", "10.128.0.0/20",
			"--dry-run",
		})
		if err != nil || code != 0 {
			t.Fatalf("--dry-run failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("--dry-run unexpectedly sent PATCH calls:\n%s", data)
		}
		for _, skipped := range []string{"vol-creating", "vol-no-mp", "vol-no-mountname"} {
			if strings.Contains(stdout, skipped) {
				t.Errorf("--dry-run stdout unexpectedly included non-mountable volume %s:\n%s", skipped, stdout)
			}
			if !strings.Contains(stderr, "Warning: skipping non-mountable volume") || !strings.Contains(stderr, skipped) {
				t.Errorf("--dry-run stderr missing skip warning for non-mountable volume %s:\n%s", skipped, stderr)
			}
		}
		if !strings.Contains(stdout, "Re-run with --yes to apply.") {
			t.Errorf("--dry-run stdout missing --yes hint:\n%s", stdout)
		}
	})

	t.Run("yes_applies_paginated_patches", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--endpoint", "https://staging-file.googleapis.com/",
			"--ranges", "10.128.0.0/20, 10.128.1.5",
			"--yes",
		})
		out := stdout + stderr
		if err != nil || code != 0 {
			t.Fatalf("rollback script failed (code=%d, err=%v):\n%s", code, err, out)
		}
		if strings.Contains(out, "Re-run with --yes") {
			t.Errorf("--yes output unexpectedly printed dry-run hint:\n%s", out)
		}
		for _, skipped := range []string{"vol-creating", "vol-no-mp", "vol-no-mountname"} {
			if !strings.Contains(stderr, "Warning: skipping non-mountable volume") || !strings.Contains(stderr, skipped) {
				t.Errorf("--yes LIST stderr missing skip warning for non-mountable volume %s:\n%s", skipped, stderr)
			}
		}
		patchBytes, err := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
		if err != nil {
			t.Fatalf("read patch_calls: %v", err)
		}
		patches := strings.Split(strings.TrimSpace(string(patchBytes)), "\n")
		if len(patches) != 3 {
			t.Fatalf("got %d PATCH calls, want 3:\n%s", len(patches), patchBytes)
		}
		for i, wantPath := range []string{
			"projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1",
			"projects/123456789/locations/us-central1/volumePools/pool1/volumes/vol-unspec-2",
			"projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-null-3",
		} {
			wantURL := "https://staging-file.googleapis.com/v1beta1/" + wantPath + "?updateMask=ipAcls"
			if !strings.Contains(patches[i], wantURL) {
				t.Errorf("patch[%d] = %q, want URL %q", i, patches[i], wantURL)
			}
			if !strings.Contains(patches[i], `"ipRanges":["10.128.0.0/20","10.128.1.5"]`) {
				t.Errorf("patch[%d] = %q, want custom ipRanges", i, patches[i])
			}
		}
		gcloudCount, err := os.ReadFile(filepath.Join(stubDir, "gcloud_count"))
		if err != nil {
			t.Fatalf("read gcloud_count: %v", err)
		}
		if strings.TrimSpace(string(gcloudCount)) != "3" {
			t.Errorf("gcloud auth print-access-token called %s times, want 3 (once per LIST page + start of Phase 2 PATCHes)", gcloudCount)
		}
		curlArgs, err := os.ReadFile(filepath.Join(stubDir, "curl_args"))
		if err != nil {
			t.Fatalf("read curl_args: %v", err)
		}
		if !strings.Contains(string(curlArgs), "pageToken=page-2") {
			t.Errorf("curl_args missing pageToken=page-2:\n%s", curlArgs)
		}
		if strings.Contains(string(curlArgs), "fake-token") {
			t.Errorf("auth token leaked into curl args:\n%s", curlArgs)
		}
		curlStdin, err := os.ReadFile(filepath.Join(stubDir, "curl_stdin"))
		if err != nil {
			t.Fatalf("read curl_stdin: %v", err)
		}
		if !strings.Contains(string(curlStdin), `header = "Authorization: Bearer fake-token-1"`) ||
			!strings.Contains(string(curlStdin), `header = "Authorization: Bearer fake-token-2"`) ||
			!strings.Contains(string(curlStdin), `header = "Authorization: Bearer fake-token-3"`) {
			t.Errorf("curl_stdin missing per-page and Phase-2 Authorization headers:\n%s", curlStdin)
		}
	})

	t.Run("volumes_404_fails_loudly_with_zero_patches", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, _, err := runScript(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
			"--volumes", "vol-hot-1,vol-does-not-exist",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit on 404 volume, got exit 0:\n%s", out)
		}
		if !strings.Contains(out, "HTTP 404") || !strings.Contains(out, "vol-does-not-exist") {
			t.Errorf("output missing HTTP 404 error for vol-does-not-exist:\n%s", out)
		}
		if _, statErr := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(statErr) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("404 in --volumes unexpectedly patched sibling volume:\n%s", data)
		}
	})

	t.Run("failed_patch_exits_nonzero_after_remaining_volumes", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_FAIL_VOL=vol-hot-1"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit when PATCH fails, got exit 0:\n%s", out)
		}
		if !strings.Contains(out, "FAILED to restore the IP ACLs of projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1") {
			t.Errorf("output missing FAILED message for vol-hot-1:\n%s", out)
		}
		patchBytes, err := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
		if err != nil {
			t.Fatalf("read patch_calls: %v", err)
		}
		patches := strings.Split(strings.TrimSpace(string(patchBytes)), "\n")
		if len(patches) != 3 {
			t.Errorf("got %d PATCH attempts, want 3 (should continue after one failure):\n%s", len(patches), patchBytes)
		}
	})

	t.Run("volumes_skips_non_mountable_with_warning", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
			"--volumes", "vol-hot-1,vol-no-mp",
			"--yes",
		})
		if err != nil || code != 0 {
			t.Fatalf("--volumes with mixed mountable/non-mountable failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !strings.Contains(stderr, "Warning: skipping non-mountable volume") || !strings.Contains(stderr, "vol-no-mp") {
			t.Errorf("stderr missing warning for vol-no-mp:\n%s", stderr)
		}
		patchBytes, err := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
		if err != nil {
			t.Fatalf("read patch_calls: %v", err)
		}
		patches := strings.Split(strings.TrimSpace(string(patchBytes)), "\n")
		if len(patches) != 1 || !strings.Contains(patches[0], "/volumes/vol-hot-1?") {
			t.Errorf("got patches %v, want only vol-hot-1", patches)
		}
	})

	t.Run("volumes_only_non_mountable_empty_target_vols_exits_cleanly", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
			"--volumes", "vol-no-mp",
			"--yes",
		})
		if err != nil || code != 0 {
			t.Fatalf("--volumes with only non-mountable failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !strings.Contains(stderr, "Warning: skipping non-mountable volume") || !strings.Contains(stderr, "vol-no-mp") {
			t.Errorf("stderr missing warning for vol-no-mp:\n%s", stderr)
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("non-mountable-only --volumes unexpectedly sent PATCH calls:\n%s", data)
		}
	})

	t.Run("volumes_malformed_name_on_second_volume_sends_zero_patches", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		badVol := `{"name": "projects/other-project/locations/us-central1/volumePools/pool1/volumes/vol-bad", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.9", "mountName": "vol_bad"}}`
		if err := os.WriteFile(filepath.Join(stubDir, "vol_vol-bad.json"), []byte(badVol), 0644); err != nil {
			t.Fatalf("write vol_vol-bad.json: %v", err)
		}
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, nil, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.128.0.0/20",
			"--volumes", "vol-hot-1,vol-bad",
			"--yes",
		})
		if err == nil || code != 1 {
			t.Fatalf("expected exit 1 for malformed .name on volume 2, got code=%d err=%v\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !strings.Contains(stderr, "refusing unexpected volume resource name") {
			t.Errorf("stderr missing refusal message:\n%s", stderr)
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("malformed volume 2 unexpectedly patched volume 1:\n%s", data)
		}
	})

	t.Run("rejects_unexpected_volume_name_from_api_with_zero_patches", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		badList := filepath.Join(stubDir, "bad_vol.json")
		badJSON := `{"volumes": [
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-good", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_good"}},
			{"name": "projects/p1/locations/us-central1/volumePools/other-pool/volumes/vol-wrong", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_wrong"}},
			{"name": "projects/other-project/locations/us-central1/volumePools/pool1/volumes/vol-cross-proj", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.6", "mountName": "vol_cross"}},
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/..", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.3", "mountName": "vol_dotdot"}}
		]}`
		if err := os.WriteFile(badList, []byte(badJSON), 0644); err != nil {
			t.Fatalf("write bad_vol.json: %v", err)
		}
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + badList}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil || code != 1 {
			t.Fatalf("expected exit 1 for unexpected volume name, got code=%d err=%v\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		for _, bad := range []string{"vol-wrong", "vol-cross-proj", "/volumes/.."} {
			if !strings.Contains(stderr, "refusing unexpected volume resource name") || !strings.Contains(stderr, bad) {
				t.Errorf("stderr missing refusal message for %s:\n%s", bad, stderr)
			}
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("unexpected volume name in Phase 1 still sent PATCH calls:\n%s", data)
		}
	})

	t.Run("escapes_dot_in_domain_project_id", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		listFile := filepath.Join(stubDir, "domain_proj.json")
		listJSON := `{"volumes": [
			{"name": "projects/example.com:p1/locations/us-central1/volumePools/pool1/volumes/vol-exact", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_exact"}},
			{"name": "projects/exampleXcom:p1/locations/us-central1/volumePools/pool1/volumes/vol-spoof", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_spoof"}}
		]}`
		if err := os.WriteFile(listFile, []byte(listJSON), 0644); err != nil {
			t.Fatalf("write domain_proj.json: %v", err)
		}
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + listFile}, []string{
			"--project", "example.com:p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit for dot-spoofed project, got 0:\n%s", out)
		}
		if !strings.Contains(out, "vol-spoof") {
			t.Errorf("output missing refused spoofed volume:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("dot-spoofed volume in Phase 1 still sent PATCH calls:\n%s", data)
		}

		// Also verify a clean list for a domain-scoped project patches vol-exact.
		binDir2, stubDir2 := setupStubs(t)
		cleanFile := filepath.Join(stubDir2, "domain_proj_clean.json")
		cleanJSON := `{"volumes": [
			{"name": "projects/example.com:p1/locations/us-central1/volumePools/pool1/volumes/vol-exact", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_exact"}}
		]}`
		if err := os.WriteFile(cleanFile, []byte(cleanJSON), 0644); err != nil {
			t.Fatalf("write domain_proj_clean.json: %v", err)
		}
		out2, code2, err2 := runScript(t, binDir2, stubDir2, []string{"STUB_LIST_FILE=" + cleanFile}, []string{
			"--project", "example.com:p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err2 != nil || code2 != 0 {
			t.Fatalf("clean domain-scoped project failed (code=%d, err=%v):\n%s", code2, err2, out2)
		}
		patchBytes, err := os.ReadFile(filepath.Join(stubDir2, "patch_calls"))
		if err != nil {
			t.Fatalf("read patch_calls: %v", err)
		}
		if !strings.Contains(string(patchBytes), "vol-exact") {
			t.Errorf("exact domain-project volume was not PATCHed:\n%s", patchBytes)
		}
	})

	t.Run("list_page2_http_error_sends_zero_patches", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_LIST_PAGE2_HTTP_ERR=1"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit on page-2 HTTP 500, got 0:\n%s", out)
		}
		if !strings.Contains(out, "HTTP 500") {
			t.Errorf("output missing HTTP 500 error:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("page-2 HTTP error unexpectedly mutated page-1 volumes:\n%s", data)
		}
	})

	t.Run("rejects_control_chars_and_preserves_pipes_in_api_fields", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			jsonBody string
		}{
			{
				name: "embedded_newline_in_name",
				jsonBody: `{"volumes": [
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-2\nHOT", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_2"}}
				]}`,
			},
			{
				name: "embedded_unit_separator_in_name",
				jsonBody: `{"volumes": [
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-2\u001fextra", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_2"}}
				]}`,
			},
			{
				name: "embedded_carriage_return_in_state",
				jsonBody: `{"volumes": [
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-2", "state": "CREATING\r", "mountPoint": {}}
				]}`,
			},
			{
				name: "embedded_nul_in_name",
				jsonBody: `{"volumes": [
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
					{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-2\u0000nul", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.2", "mountName": "vol_2"}}
				]}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				binDir, stubDir := setupStubs(t)
				badList := filepath.Join(stubDir, tc.name+".json")
				if err := os.WriteFile(badList, []byte(tc.jsonBody), 0644); err != nil {
					t.Fatalf("write %s: %v", badList, err)
				}
				out, _, err := runScript(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + badList}, []string{
					"--project", "p1",
					"--location", "us-central1",
					"--pool", "pool1",
					"--ranges", "10.0.0.0/8",
					"--yes",
				})
				if err == nil {
					t.Fatalf("expected non-zero exit for %s, got 0:\n%s", tc.name, out)
				}
				if !strings.Contains(out, "unexpected control character") {
					t.Errorf("output missing control character error:\n%s", out)
				}
				if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
					data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
					t.Errorf("control-char record unexpectedly sent PATCH calls:\n%s", data)
				}
			})
		}

		// A pipe character inside a non-mountable volume's state/name must not split fields.
		binDir, stubDir := setupStubs(t)
		pipeList := filepath.Join(stubDir, "pipe.json")
		pipeJSON := `{"volumes": [
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol-hot-1", "state": "HOT", "mountPoint": {"ipAddress": "10.0.0.1", "mountName": "vol_hot_1"}},
			{"name": "projects/p1/locations/us-central1/volumePools/pool1/volumes/vol|pipe", "state": "CREATING|PENDING"}
		]}`
		if err := os.WriteFile(pipeList, []byte(pipeJSON), 0644); err != nil {
			t.Fatalf("write pipe.json: %v", err)
		}
		stdout, stderr, code, err := runScriptStreams(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + pipeList}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err != nil || code != 0 {
			t.Fatalf("pipe-containing skipped volume failed (code=%d, err=%v)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
		}
		if !strings.Contains(stderr, "vol|pipe (state=CREATING|PENDING)") {
			t.Errorf("stderr did not preserve pipe characters intact:\n%s", stderr)
		}
	})

	t.Run("surfaces_api_error_body_without_leaking_token", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_HTTP_ERR_VOL=vol-hot-1"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit on HTTP 400 PATCH, got 0:\n%s", out)
		}
		if !strings.Contains(out, "HTTP 400") || !strings.Contains(out, "Volume Freeze and Thaw APIs are not enabled") {
			t.Errorf("output missing HTTP 400 error body:\n%s", out)
		}
		if strings.Contains(out, "fake-token") {
			t.Errorf("output leaked auth token:\n%s", out)
		}

		outList, _, errList := runScript(t, binDir, stubDir, []string{"STUB_LIST_HTTP_ERR=1"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
		})
		if errList == nil {
			t.Fatalf("expected non-zero exit on HTTP 403 LIST, got 0:\n%s", outList)
		}
		if !strings.Contains(outList, "HTTP 403") || !strings.Contains(outList, "PERMISSION_DENIED") {
			t.Errorf("LIST error output missing HTTP 403 error body:\n%s", outList)
		}
		if strings.Contains(outList, "fake-token") {
			t.Errorf("LIST error output leaked auth token:\n%s", outList)
		}
	})

	t.Run("rejects_2_page_cyclic_next_page_token", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_CYCLE_2PAGE=1"}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
			"--yes",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit for 2-page cyclic nextPageToken, got 0:\n%s", out)
		}
		if !strings.Contains(out, "repeated nextPageToken") {
			t.Errorf("output missing repeated nextPageToken error:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(stubDir, "patch_calls")); !os.IsNotExist(err) {
			data, _ := os.ReadFile(filepath.Join(stubDir, "patch_calls"))
			t.Errorf("cyclic nextPageToken unexpectedly mutated page-1 volumes:\n%s", data)
		}
	})

	t.Run("rejects_cyclic_next_page_token", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		cyclicList := filepath.Join(stubDir, "cyclic.json")
		if err := os.WriteFile(cyclicList, []byte(`{"volumes": [], "nextPageToken": "stuck-token"}`), 0644); err != nil {
			t.Fatalf("write cyclic.json: %v", err)
		}
		out, _, err := runScript(t, binDir, stubDir, []string{"STUB_LIST_FILE=" + cyclicList}, []string{
			"--project", "p1",
			"--location", "us-central1",
			"--pool", "pool1",
			"--ranges", "10.0.0.0/8",
		})
		if err == nil {
			t.Fatalf("expected non-zero exit for cyclic nextPageToken, got 0:\n%s", out)
		}
		if !strings.Contains(out, "repeated nextPageToken") {
			t.Errorf("output missing repeated nextPageToken error:\n%s", out)
		}
	})

	t.Run("rejects_malformed_access_token", func(t *testing.T) {
		binDir, stubDir := setupStubs(t)
		for _, tc := range []struct {
			name  string
			token string
		}{
			{name: "empty", token: ""},
			{name: "contains quote", token: `bad"token`},
			{name: "contains backslash", token: `bad\token`},
			{name: "contains space", token: "bad token"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, _, err := runScript(t, binDir, stubDir, []string{"STUB_TOKEN_OVERRIDE=" + tc.token}, []string{
					"--project", "p1",
					"--location", "us-central1",
					"--pool", "pool1",
					"--ranges", "10.0.0.0/8",
				})
				if err == nil {
					t.Fatalf("expected non-zero exit for malformed token %q, got 0:\n%s", tc.token, out)
				}
				if !strings.Contains(out, "empty or malformed token") {
					t.Errorf("output missing token validation error:\n%s", out)
				}
			})
		}
	})
}
