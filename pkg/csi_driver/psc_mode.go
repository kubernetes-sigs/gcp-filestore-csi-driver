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

package driver

import (
	"fmt"
	"strings"
)

const (
	PSCEndpointModeAuto   = "auto"
	PSCEndpointModeManual = "manual"
)

// ValidatePSCEndpointMode validates and normalizes the PSC endpoint creation mode flag value.
func ValidatePSCEndpointMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case PSCEndpointModeAuto:
		return PSCEndpointModeAuto, nil
	case PSCEndpointModeManual:
		return PSCEndpointModeManual, nil
	default:
		return "", fmt.Errorf("invalid --psc-endpoint-creation-mode %q: must be %q or %q", mode, PSCEndpointModeAuto, PSCEndpointModeManual)
	}
}

// resolvePSCEndpointMode is the single selection point deciding whether PSC provisioning
// uses the automatic Filestore-managed flow ("auto") or the driver-managed manual flow ("manual").
// Today it uses only the driver default; future StorageClass override support only needs to check params here.
func resolvePSCEndpointMode(_ map[string]string, driverDefault string) (string, error) {
	if strings.TrimSpace(driverDefault) == "" {
		return PSCEndpointModeAuto, nil
	}
	return ValidatePSCEndpointMode(driverDefault)
}

func hasParamIgnoreCase(params map[string]string, key string) bool {
	_, ok := getParamIgnoreCase(params, key)
	return ok
}

func getParamIgnoreCase(params map[string]string, key string) (string, bool) {
	for k, v := range params {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}
