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

package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	ForwardingRuleStatusAccepted = "ACCEPTED"
	ForwardingRuleStatusPending  = "PENDING"
	ForwardingRuleStatusRejected = "REJECTED"
	ForwardingRuleStatusClosed   = "CLOSED"

	pscResourceNameSuffix = "-psc"
	opPollInterval        = 2 * time.Second
	opPollTimeout         = 2 * time.Minute
)

type Address struct {
	Name        string
	IP          string
	SelfLink    string
	Subnetwork  string
	Description string
}

type ForwardingRule struct {
	Name                string
	IPAddress           string
	Target              string
	Subnetwork          string
	Network             string
	Description         string
	PscConnectionID     string
	PscConnectionStatus string
}

type Service interface {
	GetOrCreateAddress(ctx context.Context, project, region, name, subnetwork, requestedIP, description string) (*Address, error)
	DeleteAddress(ctx context.Context, project, region, name, expectedDescription string) error
	GetOrCreatePSCForwardingRule(ctx context.Context, project, region, name, address, targetServiceAttachment, network, description string) (*ForwardingRule, error)
	GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error)
	DeleteForwardingRule(ctx context.Context, project, region, name, expectedDescription string) error
}

type computeServiceManager struct {
	addresses       *computev1.AddressesService
	forwardingRules *computev1.ForwardingRulesService
	operations      *computev1.RegionOperationsService
}

var _ Service = &computeServiceManager{}

func PSCEndpointResourceName(instanceName string) string { return instanceName + pscResourceNameSuffix }

// BuildPSCOwnershipDescription marks Compute resources owned by the driver (internal addresses and PSC FRs reject labels).
func BuildPSCOwnershipDescription(driverName, instanceName string) string {
	return fmt.Sprintf("created-by=%s;instance=%s", driverName, instanceName)
}

func NewComputeService(version string, client *http.Client, endpoint string) (Service, error) {
	opts := []option.ClientOption{
		option.WithHTTPClient(client),
		option.WithUserAgent(fmt.Sprintf("Google Cloud Filestore CSI Driver/%s (%s %s)", version, runtime.GOOS, runtime.GOARCH)),
	}
	if endpoint != "" {
		opts = append(opts, option.WithEndpoint(endpoint))
	}
	svc, err := computev1.NewService(context.Background(), opts...)
	if err != nil {
		return nil, err
	}
	klog.Infof("Using endpoint %q for compute", svc.BasePath)
	return &computeServiceManager{
		addresses:       computev1.NewAddressesService(svc),
		forwardingRules: computev1.NewForwardingRulesService(svc),
		operations:      computev1.NewRegionOperationsService(svc),
	}, nil
}

func getOrInsert[T any](
	get func() (T, error),
	insert func() (*computev1.Operation, error),
	waitOp func(*computev1.Operation) error,
	validate func(T) error,
) (T, error) {
	adopt := func() (T, error) {
		var zero T
		existing, err := get()
		if err != nil {
			return zero, err
		}
		if err := validate(existing); err != nil {
			return zero, err
		}
		return existing, nil
	}
	if existing, err := get(); err == nil {
		if err := validate(existing); err != nil {
			var zero T
			return zero, err
		}
		return existing, nil
	} else if !IsNotFoundErr(err) {
		var zero T
		return zero, err
	}
	op, err := insert()
	if err == nil {
		err = waitOp(op)
	}
	if err != nil {
		if IsAlreadyExistsErr(err) {
			if adopted, adoptErr := adopt(); adoptErr == nil || !IsNotFoundErr(adoptErr) {
				return adopted, adoptErr
			}
		}
		var zero T
		return zero, err
	}
	return get()
}

func (m *computeServiceManager) GetOrCreateAddress(ctx context.Context, project, region, name, subnetwork, requestedIP, description string) (*Address, error) {
	return getOrInsert(
		func() (*Address, error) { return m.getAddress(ctx, project, region, name) },
		func() (*computev1.Operation, error) {
			return m.addresses.Insert(project, region, &computev1.Address{
				Name: name, AddressType: "INTERNAL", Purpose: "GCE_ENDPOINT",
				Subnetwork: subnetwork, Address: requestedIP, Description: description,
			}).Context(ctx).Do()
		},
		func(op *computev1.Operation) error { return m.waitForRegionOp(ctx, project, region, op) },
		func(a *Address) error { return validateExistingAddress(a, requestedIP, description) },
	)
}

func (m *computeServiceManager) GetOrCreatePSCForwardingRule(ctx context.Context, project, region, name, address, targetServiceAttachment, network, description string) (*ForwardingRule, error) {
	return getOrInsert(
		func() (*ForwardingRule, error) { return m.GetForwardingRule(ctx, project, region, name) },
		func() (*computev1.Operation, error) {
			// PSC forwarding rules omit loadBalancingScheme and subnetwork (inherited from the reserved Address).
			return m.forwardingRules.Insert(project, region, &computev1.ForwardingRule{
				Name: name, IPAddress: address, Target: targetServiceAttachment, Network: network, Description: description,
			}).Context(ctx).Do()
		},
		func(op *computev1.Operation) error { return m.waitForRegionOp(ctx, project, region, op) },
		func(fr *ForwardingRule) error {
			return validateExistingForwardingRule(fr, targetServiceAttachment, description)
		},
	)
}

func (m *computeServiceManager) deleteOwned(
	ctx context.Context, project, region, kind, name, expectedDesc string,
	getDesc func() (string, error),
	doDelete func() (*computev1.Operation, error),
) error {
	desc, err := getDesc()
	if err != nil {
		if IsNotFoundErr(err) {
			return nil
		}
		return err
	}
	if expectedDesc != "" && desc != expectedDesc {
		klog.Warningf("Skipping deletion of compute %s %s in %s/%s: description %q != %q", kind, name, project, region, desc, expectedDesc)
		return nil
	}
	op, err := doDelete()
	if err == nil {
		err = m.waitForRegionOp(ctx, project, region, op)
	}
	if IsNotFoundErr(err) {
		return nil
	}
	return err
}

func (m *computeServiceManager) DeleteAddress(ctx context.Context, project, region, name, expectedDescription string) error {
	return m.deleteOwned(ctx, project, region, "address", name, expectedDescription,
		func() (string, error) {
			a, err := m.getAddress(ctx, project, region, name)
			if err != nil {
				return "", err
			}
			return a.Description, nil
		},
		func() (*computev1.Operation, error) {
			return m.addresses.Delete(project, region, name).Context(ctx).Do()
		},
	)
}

func (m *computeServiceManager) DeleteForwardingRule(ctx context.Context, project, region, name, expectedDescription string) error {
	return m.deleteOwned(ctx, project, region, "forwarding rule", name, expectedDescription,
		func() (string, error) {
			fr, err := m.GetForwardingRule(ctx, project, region, name)
			if err != nil {
				return "", err
			}
			return fr.Description, nil
		},
		func() (*computev1.Operation, error) {
			return m.forwardingRules.Delete(project, region, name).Context(ctx).Do()
		},
	)
}

func (m *computeServiceManager) getAddress(ctx context.Context, project, region, name string) (*Address, error) {
	a, err := m.addresses.Get(project, region, name).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	return &Address{Name: a.Name, IP: a.Address, SelfLink: a.SelfLink, Subnetwork: a.Subnetwork, Description: a.Description}, nil
}

func (m *computeServiceManager) GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error) {
	fr, err := m.forwardingRules.Get(project, region, name).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	connID := ""
	if fr.PscConnectionId != 0 {
		connID = strconv.FormatUint(fr.PscConnectionId, 10)
	}
	return &ForwardingRule{
		Name: fr.Name, IPAddress: fr.IPAddress, Target: fr.Target, Subnetwork: fr.Subnetwork,
		Network: fr.Network, Description: fr.Description, PscConnectionID: connID, PscConnectionStatus: fr.PscConnectionStatus,
	}, nil
}

func (m *computeServiceManager) waitForRegionOp(ctx context.Context, project, region string, op *computev1.Operation) error {
	if op == nil {
		return nil
	}
	if op.Status == "DONE" {
		return operationError(op)
	}
	return wait.PollUntilContextTimeout(ctx, opPollInterval, opPollTimeout, true, func(ctx context.Context) (bool, error) {
		pollOp, err := m.operations.Get(project, region, op.Name).Context(ctx).Do()
		if err != nil {
			return false, err
		}
		if pollOp.Status != "DONE" {
			return false, nil
		}
		return true, operationError(pollOp)
	})
}

func operationError(op *computev1.Operation) error {
	if op == nil || op.Error == nil || len(op.Error.Errors) == 0 {
		return nil
	}
	var msgs []string
	var errItems []googleapi.ErrorItem
	for _, e := range op.Error.Errors {
		if e == nil {
			continue
		}
		errItems = append(errItems, googleapi.ErrorItem{Reason: e.Code, Message: e.Message})
		if e.Message != "" {
			msgs = append(msgs, e.Code+": "+e.Message)
		} else {
			msgs = append(msgs, e.Code)
		}
	}
	httpStatus := int(op.HttpErrorStatusCode)
	if httpStatus == 0 {
		httpStatus = http.StatusInternalServerError
	}
	msg := strings.Join(msgs, "; ")
	if msg == "" {
		msg = op.HttpErrorMessage
	}
	return &googleapi.Error{Code: httpStatus, Message: msg, Errors: errItems}
}

func conflictErr(msg string) error {
	return &googleapi.Error{Code: http.StatusConflict, Message: msg, Errors: []googleapi.ErrorItem{{Reason: "alreadyExists"}}}
}

func validateExistingAddress(existing *Address, requestedIP, expectedDescription string) error {
	if expectedDescription != "" && existing.Description != expectedDescription {
		return conflictErr(fmt.Sprintf("address %s already exists with unexpected description %q", existing.Name, existing.Description))
	}
	if requestedIP != "" && existing.IP != requestedIP {
		return conflictErr(fmt.Sprintf("address %s already exists with IP %s, requested %s", existing.Name, existing.IP, requestedIP))
	}
	return nil
}

func validateExistingForwardingRule(existing *ForwardingRule, targetServiceAttachment, expectedDescription string) error {
	if expectedDescription != "" && existing.Description != expectedDescription {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists with unexpected description %q", existing.Name, existing.Description))
	}
	if !ServiceAttachmentTargetsMatch(existing.Target, targetServiceAttachment) {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists targeting %q, expected %q", existing.Name, existing.Target, targetServiceAttachment))
	}
	return nil
}

// NormalizeServiceAttachmentTarget extracts "regions/<region>/serviceAttachments/<name>", ignoring scheme/host/apiVersion/project.
func NormalizeServiceAttachmentTarget(target string) string {
	path := target
	if strings.Contains(path, "://") {
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return ""
		}
		path = u.Path
	} else if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 6 && parts[0] == "compute" && parts[1] != "" {
		parts = parts[2:]
	}
	if len(parts) == 6 && parts[0] == "projects" && parts[1] != "" {
		parts = parts[2:]
	}
	if len(parts) == 4 && parts[0] == "regions" && parts[1] != "" && parts[2] == "serviceAttachments" && parts[3] != "" {
		return strings.Join(parts, "/")
	}
	return ""
}

func ServiceAttachmentTargetsMatch(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	if na, nb := NormalizeServiceAttachmentTarget(a), NormalizeServiceAttachmentTarget(b); na != "" || nb != "" {
		return na == nb
	}
	return a == b
}

func hasGoogleAPIError(err error, statusCode int, reasons ...string) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	if statusCode != 0 && apiErr.Code == statusCode {
		return true
	}
	for _, e := range apiErr.Errors {
		for _, r := range reasons {
			if e.Reason == r {
				return true
			}
		}
	}
	return false
}

func IsNotFoundErr(err error) bool { return hasGoogleAPIError(err, http.StatusNotFound, "notFound") }
func IsAlreadyExistsErr(err error) bool {
	return hasGoogleAPIError(err, http.StatusConflict, "alreadyExists", "duplicate")
}
func IsPermissionDeniedErr(err error) bool {
	return err != nil && (hasGoogleAPIError(err, http.StatusForbidden, "forbidden", "insufficientPermissions") || strings.Contains(err.Error(), "PERMISSION_DENIED"))
}

func IsSubnetExhaustedErr(err error) bool {
	if err == nil {
		return false
	}
	if hasGoogleAPIError(err, http.StatusTooManyRequests, "IP_SPACE_EXHAUSTED", "QUOTA_EXCEEDED", "RATE_LIMIT_EXCEEDED", "RESOURCE_EXHAUSTED") {
		return true
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "IP_SPACE_EXHAUSTED") || strings.Contains(msg, "RESOURCE_EXHAUSTED") ||
		strings.Contains(msg, "QUOTA_EXCEEDED") || strings.Contains(msg, "NO FREE IP") ||
		(strings.Contains(msg, "IP RANGE") && strings.Contains(msg, "EXHAUSTED"))
}
