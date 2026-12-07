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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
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
	// ForwardingRuleStatus* describe PSC forwarding rule connection states.
	ForwardingRuleStatusAccepted       = "ACCEPTED"
	ForwardingRuleStatusPending        = "PENDING"
	ForwardingRuleStatusRejected       = "REJECTED"
	ForwardingRuleStatusClosed         = "CLOSED"
	ForwardingRuleStatusNeedsAttention = "NEEDS_ATTENTION"

	addressTypeInternal       = "INTERNAL"
	addressPurposeGCEEndpoint = "GCE_ENDPOINT"

	pscResourceNameSuffix = "-psc"
	pscHashLen            = 12
	maxRFC1035NameLen     = 63
	opPollInterval        = 2 * time.Second
	opPollTimeout         = 2 * time.Minute
)

var (
	// ErrResourceConflict indicates an existing resource mismatches requested ownership or attributes.
	ErrResourceConflict = errors.New("compute resource conflict")
	// ErrOwnerMismatch indicates Delete* found a resource owned by a different description.
	ErrOwnerMismatch = errors.New("compute resource owner mismatch")
)

// PollOpts configures polling interval and timeout for Compute regional operations.
type PollOpts struct{ Interval, Timeout time.Duration }

// Address holds Compute internal address fields used by PSC provisioning.
type Address struct{ Name, IP, SelfLink, Subnetwork, Description, AddressType, Purpose string }

// ForwardingRule holds Compute PSC forwarding rule fields used by provisioning.
type ForwardingRule struct{ Name, IPAddress, Target, Subnetwork, Network, Description, PscConnectionID, PscConnectionStatus string }

// AddressSpec defines parameters for GetOrCreateAddress.
// Subnetwork must be projects/<project>/regions/<region>/subnetworks/<name> or a full http(s) URL.
type AddressSpec struct{ Project, Region, Name, Subnetwork, RequestedIP, Owner string }

// PSCForwardingRuleSpec defines parameters for GetOrCreatePSCForwardingRule.
// TargetServiceAttachment must be projects/<project>/regions/<region>/serviceAttachments/<name> or a full http(s) URL.
// Network must be projects/<project>/global/networks/<name> or a full http(s) URL.
// ExpectedIP must be a valid IP literal when Address is a resource URL or path; when ExpectedIP is empty, Address must be a valid IP literal.
// Created forwarding rules allow same-region access only (AllowPscGlobalAccess is not enabled).
type PSCForwardingRuleSpec struct{ Project, Region, Name, Address, ExpectedIP, TargetServiceAttachment, Network, Owner string }

// Service manages regional internal addresses and PSC forwarding rules.
type Service interface {
	// GetOrCreateAddress reserves or adopts an INTERNAL GCE_ENDPOINT address (Project, Region, Name, Subnetwork, Owner required; Subnetwork as projects/<project>/regions/<region>/subnetworks/<name> or full URL); mismatches return ErrResourceConflict.
	GetOrCreateAddress(ctx context.Context, spec AddressSpec) (*Address, error)
	// DeleteAddress deletes an address owned by expectedOwner; missing returns nil and mismatch returns ErrOwnerMismatch without deleting.
	DeleteAddress(ctx context.Context, project, region, name, expectedOwner string) error
	// GetOrCreatePSCForwardingRule creates or adopts a PSC rule (Project, Region, Name, Address, TargetServiceAttachment, Network, Owner required; TargetServiceAttachment as projects/<project>/regions/<region>/serviceAttachments/<name> or full URL; Network as projects/<project>/global/networks/<name> or full URL; ExpectedIP required when Address is not an IP literal; mismatch returns ErrResourceConflict).
	// Created rules allow same-region access only (AllowPscGlobalAccess is not enabled).
	// Callers must inspect PscConnectionStatus: new rules start PENDING until producer registration moves them to ACCEPTED; handle REJECTED/CLOSED/NEEDS_ATTENTION.
	GetOrCreatePSCForwardingRule(ctx context.Context, spec PSCForwardingRuleSpec) (*ForwardingRule, error)
	// GetForwardingRule fetches a forwarding rule so callers can inspect PscConnectionStatus (PENDING/ACCEPTED/REJECTED/CLOSED/NEEDS_ATTENTION) and PscConnectionID.
	GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error)
	// DeleteForwardingRule deletes a forwarding rule owned by expectedOwner; missing returns nil and mismatch returns ErrOwnerMismatch without deleting.
	DeleteForwardingRule(ctx context.Context, project, region, name, expectedOwner string) error
}

type computeServiceManager struct {
	addresses       *computev1.AddressesService
	forwardingRules *computev1.ForwardingRulesService
	operations      *computev1.RegionOperationsService
	poll            PollOpts
}

type serviceOption func(*computeServiceManager)

func withPollOpts(opts PollOpts) serviceOption {
	return func(m *computeServiceManager) { m.poll = opts }
}

var _ Service = &computeServiceManager{}

// PSCEndpointResourceName returns a deterministic RFC 1035 name (<=63 chars) scoped by project, location, and instanceName.
func PSCEndpointResourceName(project, location, instanceName string) string {
	sum := sha256.Sum256([]byte(project + "/" + location + "/" + instanceName))
	hash := hex.EncodeToString(sum[:])[:pscHashLen]
	var b strings.Builder
	for _, c := range strings.ToLower(instanceName) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	prefix := b.String()
	if prefix == "" || prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "f-" + prefix
	}
	const maxPrefix = maxRFC1035NameLen - 1 - pscHashLen - len(pscResourceNameSuffix)
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	return strings.TrimRight(prefix, "-") + "-" + hash + pscResourceNameSuffix
}

// BuildPSCOwnershipDescription formats the ownership description on driver-managed Compute resources (which reject labels).
func BuildPSCOwnershipDescription(driverName, project, location, instanceName string) string {
	return fmt.Sprintf("created-by=%s;project=%s;location=%s;instance=%s", driverName, project, location, instanceName)
}

// NewComputeService constructs a Compute Engine Service with the given HTTP client and optional endpoint override.
// When endpoint is non-empty, it must include the /compute/v1/ path suffix because a bare 404 from a wrong base path would make Delete* treat a missing endpoint as already deleted.
// Callers configuring non-default endpoints should validate that they use https before wiring them in production.
func NewComputeService(version string, client *http.Client, endpoint string) (Service, error) {
	return newComputeService(version, client, endpoint)
}

func newComputeService(version string, client *http.Client, endpoint string, extraOpts ...serviceOption) (Service, error) {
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
	m := &computeServiceManager{
		addresses: computev1.NewAddressesService(svc), forwardingRules: computev1.NewForwardingRulesService(svc),
		operations: computev1.NewRegionOperationsService(svc),
	}
	for _, opt := range extraOpts {
		opt(m)
	}
	return m, nil
}

func requireFields(project, region, name, owner string) error {
	if project == "" || region == "" || name == "" || owner == "" {
		return fmt.Errorf("project, region, name, and owner must be non-empty")
	}
	return nil
}

func validateAddressSpec(spec AddressSpec) error {
	if err := requireFields(spec.Project, spec.Region, spec.Name, spec.Owner); err != nil {
		return err
	}
	if _, _, _, ok := parseResourcePath(spec.Subnetwork, "regions", "subnetworks"); !ok {
		return fmt.Errorf("subnetwork must be projects/<project>/regions/<region>/subnetworks/<name> or a full URL, got %q", spec.Subnetwork)
	}
	return nil
}

func validatePSCForwardingRuleSpec(spec PSCForwardingRuleSpec) error {
	if err := requireFields(spec.Project, spec.Region, spec.Name, spec.Owner); err != nil {
		return err
	}
	if spec.Address == "" {
		return fmt.Errorf("address must be non-empty")
	}
	if spec.ExpectedIP != "" {
		if net.ParseIP(spec.ExpectedIP) == nil {
			return fmt.Errorf("expectedIP must be a valid IP literal, got %q", spec.ExpectedIP)
		}
		if net.ParseIP(spec.Address) != nil && spec.Address != spec.ExpectedIP {
			return fmt.Errorf("expectedIP %q does not match IP literal address %q", spec.ExpectedIP, spec.Address)
		}
	} else if net.ParseIP(spec.Address) == nil {
		return fmt.Errorf("expectedIP must be set when address %q is not an IP literal", spec.Address)
	}
	if _, _, _, ok := parseResourcePath(spec.TargetServiceAttachment, "regions", "serviceAttachments"); !ok {
		return fmt.Errorf("targetServiceAttachment must be projects/<project>/regions/<region>/serviceAttachments/<name> or a full URL, got %q", spec.TargetServiceAttachment)
	}
	if _, _, _, ok := parseResourcePath(spec.Network, "global", "networks"); !ok {
		return fmt.Errorf("network must be projects/<project>/global/networks/<name> or a full URL, got %q", spec.Network)
	}
	return nil
}

func getOrInsert[T any](get func() (T, error), insert func() (*computev1.Operation, error), waitOp func(*computev1.Operation) error, validate func(T) error) (T, error) {
	var zero T
	check := func() (T, error) {
		existing, err := get()
		if err == nil {
			if err = validate(existing); err != nil {
				return zero, err
			}
		}
		return existing, err
	}
	if existing, err := check(); err == nil || !IsNotFoundErr(err) {
		return existing, err
	}
	op, err := insert()
	if err == nil {
		err = waitOp(op)
	}
	if err != nil {
		if IsAlreadyExistsErr(err) {
			adopted, adoptErr := check()
			if adoptErr == nil || !IsNotFoundErr(adoptErr) {
				return adopted, adoptErr
			}
			return zero, fmt.Errorf("resource insert returned conflict but follow-up get returned not found (last conflict: %v)", err)
		}
		return zero, err
	}
	return check()
}

func (m *computeServiceManager) GetOrCreateAddress(ctx context.Context, spec AddressSpec) (*Address, error) {
	if err := validateAddressSpec(spec); err != nil {
		return nil, err
	}
	return getOrInsert(
		func() (*Address, error) { return m.getAddress(ctx, spec.Project, spec.Region, spec.Name) },
		func() (*computev1.Operation, error) {
			return m.addresses.Insert(spec.Project, spec.Region, &computev1.Address{
				Name: spec.Name, AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint,
				Subnetwork: spec.Subnetwork, Address: spec.RequestedIP, Description: spec.Owner,
			}).Context(ctx).Do()
		},
		func(op *computev1.Operation) error { return m.waitForRegionOp(ctx, spec.Project, spec.Region, op) },
		func(a *Address) error { return validateExistingAddress(a, spec) },
	)
}

func (m *computeServiceManager) GetOrCreatePSCForwardingRule(ctx context.Context, spec PSCForwardingRuleSpec) (*ForwardingRule, error) {
	if err := validatePSCForwardingRuleSpec(spec); err != nil {
		return nil, err
	}
	return getOrInsert(
		func() (*ForwardingRule, error) { return m.GetForwardingRule(ctx, spec.Project, spec.Region, spec.Name) },
		func() (*computev1.Operation, error) {
			// PSC forwarding rules omit loadBalancingScheme and subnetwork (inherited from the reserved Address).
			return m.forwardingRules.Insert(spec.Project, spec.Region, &computev1.ForwardingRule{
				Name: spec.Name, IPAddress: spec.Address, Target: spec.TargetServiceAttachment, Network: spec.Network, Description: spec.Owner,
			}).Context(ctx).Do()
		},
		func(op *computev1.Operation) error { return m.waitForRegionOp(ctx, spec.Project, spec.Region, op) },
		func(fr *ForwardingRule) error { return validateExistingForwardingRule(fr, spec) },
	)
}

func (m *computeServiceManager) deleteOwned(ctx context.Context, project, region, kind, name, expectedOwner string, getDesc func() (string, error), doDelete func() (*computev1.Operation, error)) error {
	if err := requireFields(project, region, name, expectedOwner); err != nil {
		return err
	}
	desc, err := getDesc()
	if err != nil {
		if IsNotFoundErr(err) {
			return nil
		}
		return err
	}
	if desc != expectedOwner {
		return ownerMismatchErr(kind, name, project, region, desc, expectedOwner)
	}
	op, err := doDelete()
	if err != nil {
		if IsNotFoundErr(err) {
			return nil
		}
		return err
	}
	err = m.waitForRegionOp(ctx, project, region, op)
	if IsNotFoundErr(err) {
		if _, getErr := getDesc(); IsNotFoundErr(getErr) {
			return nil
		} else if getErr != nil {
			return fmt.Errorf("deleting %s %s: operation returned not found and re-check failed: %v", kind, name, getErr)
		}
		return fmt.Errorf("deleting %s %s: operation returned not found while resource still exists", kind, name)
	}
	return err
}

func (m *computeServiceManager) DeleteAddress(ctx context.Context, project, region, name, expectedOwner string) error {
	return m.deleteOwned(ctx, project, region, "address", name, expectedOwner,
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

func (m *computeServiceManager) DeleteForwardingRule(ctx context.Context, project, region, name, expectedOwner string) error {
	return m.deleteOwned(ctx, project, region, "forwarding rule", name, expectedOwner,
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
	if a == nil {
		return nil, fmt.Errorf("compute addresses.get returned empty response for %s/%s/%s", project, region, name)
	}
	return &Address{
		Name: a.Name, IP: a.Address, SelfLink: a.SelfLink, Subnetwork: a.Subnetwork,
		Description: a.Description, AddressType: a.AddressType, Purpose: a.Purpose,
	}, nil
}

func (m *computeServiceManager) GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error) {
	fr, err := m.forwardingRules.Get(project, region, name).Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	if fr == nil {
		return nil, fmt.Errorf("compute forwardingRules.get returned empty response for %s/%s/%s", project, region, name)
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
		return fmt.Errorf("compute operation response was nil")
	}
	if op.Status == "DONE" {
		return operationError(op)
	}
	if op.Name == "" {
		return fmt.Errorf("compute operation returned status %q without a name", op.Status)
	}
	interval, timeout := m.poll.Interval, m.poll.Timeout
	if interval <= 0 {
		interval = opPollInterval
	}
	if timeout <= 0 {
		timeout = opPollTimeout
	}
	var lastPollErr error
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		pollOp, err := m.operations.Get(project, region, op.Name).Context(ctx).Do()
		if err != nil {
			if ctx.Err() == nil && isTransientPollError(err) {
				lastPollErr = err
				return false, nil
			}
			return false, err
		}
		if pollOp == nil || pollOp.Status != "DONE" {
			return false, nil
		}
		return true, operationError(pollOp)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		if lastPollErr != nil {
			return fmt.Errorf("timed out waiting for compute operation %s (last poll error: %v): %w", op.Name, lastPollErr, err)
		}
		return fmt.Errorf("timed out waiting for compute operation %s: %w", op.Name, err)
	}
	return err
}

func isTransientPollError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && (apiErr.Code == http.StatusTooManyRequests || apiErr.Code >= http.StatusInternalServerError)
}

func operationError(op *computev1.Operation) error {
	if op == nil {
		return nil
	}
	var msgs []string
	var errItems []googleapi.ErrorItem
	if op.Error != nil {
		for _, e := range op.Error.Errors {
			if e == nil {
				continue
			}
			errItems = append(errItems, googleapi.ErrorItem{Reason: e.Code, Message: e.Message})
			m := e.Code
			if e.Message != "" {
				m += ": " + e.Message
			}
			msgs = append(msgs, m)
		}
	}
	httpStatus := int(op.HttpErrorStatusCode)
	if len(errItems) == 0 && httpStatus < http.StatusBadRequest {
		return nil
	}
	if httpStatus == 0 {
		httpStatus = http.StatusInternalServerError
	}
	msg := strings.Join(msgs, "; ")
	if msg == "" {
		if msg = op.HttpErrorMessage; msg == "" {
			msg = fmt.Sprintf("operation %s failed with HTTP status %d", op.Name, httpStatus)
		}
	}
	return &googleapi.Error{Code: httpStatus, Message: msg, Errors: errItems}
}

func conflictErr(msg string) error { return fmt.Errorf("%w: %s", ErrResourceConflict, msg) }

func ownerMismatchErr(kind, name, project, region, actual, expected string) error {
	return fmt.Errorf("%w: %s %s in %s/%s has description %q, expected %q", ErrOwnerMismatch, kind, name, project, region, actual, expected)
}

func validateExistingAddress(existing *Address, spec AddressSpec) error {
	if existing.Description != spec.Owner {
		return conflictErr(fmt.Sprintf("address %s already exists with unexpected description %q", existing.Name, existing.Description))
	}
	if existing.AddressType != addressTypeInternal {
		return conflictErr(fmt.Sprintf("address %s already exists with addressType %q, expected %q", existing.Name, existing.AddressType, addressTypeInternal))
	}
	if existing.Purpose != addressPurposeGCEEndpoint {
		return conflictErr(fmt.Sprintf("address %s already exists with purpose %q, expected %q", existing.Name, existing.Purpose, addressPurposeGCEEndpoint))
	}
	if existing.IP == "" {
		return conflictErr(fmt.Sprintf("address %s already exists with empty IP", existing.Name))
	}
	if spec.RequestedIP != "" && existing.IP != spec.RequestedIP {
		return conflictErr(fmt.Sprintf("address %s already exists with IP %s, requested %s", existing.Name, existing.IP, spec.RequestedIP))
	}
	if !subnetworksMatch(existing.Subnetwork, spec.Subnetwork) {
		return conflictErr(fmt.Sprintf("address %s already exists in subnetwork %q, expected %q", existing.Name, existing.Subnetwork, spec.Subnetwork))
	}
	return nil
}

func validateExistingForwardingRule(existing *ForwardingRule, spec PSCForwardingRuleSpec) error {
	if existing.Description != spec.Owner {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists with unexpected description %q", existing.Name, existing.Description))
	}
	expectedIP := spec.ExpectedIP
	if expectedIP == "" {
		expectedIP = spec.Address
	}
	if existing.IPAddress == "" || existing.IPAddress != expectedIP {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists with IP %q, expected %q", existing.Name, existing.IPAddress, expectedIP))
	}
	if !ServiceAttachmentTargetsMatch(existing.Target, spec.TargetServiceAttachment) {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists targeting %q, expected %q", existing.Name, existing.Target, spec.TargetServiceAttachment))
	}
	if !NetworksMatch(existing.Network, spec.Network) {
		return conflictErr(fmt.Sprintf("forwarding rule %s already exists in network %q, expected %q", existing.Name, existing.Network, spec.Network))
	}
	return nil
}

func parseResourcePath(raw, scope, kind string) (project, region, name string, ok bool) {
	if raw == "" {
		return "", "", "", false
	}
	path := raw
	if strings.Contains(path, "://") {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", "", "", false
		}
		path = u.Path
	} else if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "compute" && parts[1] != "" {
		parts = parts[2:]
	}
	if scope == "global" {
		if len(parts) != 5 || parts[0] != "projects" || parts[1] == "" || parts[2] != "global" || parts[3] != kind || parts[4] == "" {
			return "", "", "", false
		}
		return parts[1], "", parts[4], true
	}
	if len(parts) != 6 || parts[0] != "projects" || parts[1] == "" || parts[2] != "regions" || parts[3] == "" || parts[4] != kind || parts[5] == "" {
		return "", "", "", false
	}
	return parts[1], parts[3], parts[5], true
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// resourcesMatch compares two resource paths or URLs of the given scope and kind.
// Because this client has no project-ID-to-number resolver, a numeric project number matches any non-numeric project ID; callers must verify cross-form project identity when needed.
func resourcesMatch(a, b, scope, kind string) bool {
	pa, ra, na, oka := parseResourcePath(a, scope, kind)
	pb, rb, nb, okb := parseResourcePath(b, scope, kind)
	projMatch := pa != "" && pb != "" && (pa == pb || isAllDigits(pa) != isAllDigits(pb))
	return oka && okb && ra == rb && na == nb && projMatch
}

func subnetworksMatch(a, b string) bool { return resourcesMatch(a, b, "regions", "subnetworks") }

// NetworksMatch reports whether a and b refer to the same global network (allowing project ID vs. number).
func NetworksMatch(a, b string) bool { return resourcesMatch(a, b, "global", "networks") }

// ServiceAttachmentTargetsMatch reports whether a and b refer to the same regional service attachment.
// Empty or unparseable targets return false; a project number matches a non-numeric project ID.
func ServiceAttachmentTargetsMatch(a, b string) bool {
	return resourcesMatch(a, b, "regions", "serviceAttachments")
}

func hasGoogleAPIError(err error, statusCode int, reasons ...string) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	if len(reasons) > 0 && len(apiErr.Errors) > 0 {
		for _, e := range apiErr.Errors {
			for _, r := range reasons {
				if strings.EqualFold(e.Reason, r) {
					return true
				}
			}
		}
		return false
	}
	return statusCode != 0 && apiErr.Code == statusCode
}

// IsNotFoundErr reports whether err is a notFound or RESOURCE_NOT_FOUND error (or 404 with no error reasons).
func IsNotFoundErr(err error) bool {
	return hasGoogleAPIError(err, http.StatusNotFound, "notFound", "RESOURCE_NOT_FOUND")
}

// IsAlreadyExistsErr reports whether err is an alreadyExists, duplicate, or RESOURCE_ALREADY_EXISTS error (or 409 with no error reasons).
func IsAlreadyExistsErr(err error) bool {
	return hasGoogleAPIError(err, http.StatusConflict, "alreadyExists", "duplicate", "RESOURCE_ALREADY_EXISTS")
}

// IsPermissionDeniedErr reports whether err is forbidden/insufficientPermissions (or 403 with no reasons, or PERMISSION_DENIED).
func IsPermissionDeniedErr(err error) bool {
	return err != nil && (hasGoogleAPIError(err, http.StatusForbidden, "forbidden", "insufficientPermissions") || strings.Contains(err.Error(), "PERMISSION_DENIED"))
}

// IsSubnetExhaustedErr reports whether err indicates the subnetwork ran out of IPs (IP_SPACE_EXHAUSTED).
func IsSubnetExhaustedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	return hasGoogleAPIError(err, 0, "IP_SPACE_EXHAUSTED") || strings.Contains(msg, "IP_SPACE_EXHAUSTED") ||
		strings.Contains(msg, "NO FREE IP") || (strings.Contains(msg, "IP RANGE") && strings.Contains(msg, "EXHAUSTED"))
}
