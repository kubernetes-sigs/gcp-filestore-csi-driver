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
	"fmt"
	"net/http"
	"strings"
	"sync"

	"google.golang.org/api/googleapi"
)

// FakeService is an in-memory Service fake for unit tests.
type FakeService struct {
	mu                        sync.Mutex
	Addresses                 map[string]*Address
	ForwardingRules           map[string]*ForwardingRule
	DeleteLog                 []string
	DeleteForwardingRuleCalls int
	DeleteAddressCalls        int
	nextIPOctet               int
	nextConnID                int

	GetOrCreateAddressErr           error
	GetOrCreatePSCForwardingRuleErr error
	GetForwardingRuleErr            error
	DeleteAddressErr                error
	DeleteForwardingRuleErr         error
	DefaultPscConnectionStatus      string
}

var _ Service = &FakeService{}

// NewFakeService returns an initialized FakeService whose new forwarding rules default to PENDING.
func NewFakeService() *FakeService {
	return &FakeService{
		Addresses: make(map[string]*Address), ForwardingRules: make(map[string]*ForwardingRule),
		nextIPOctet: 10, nextConnID: 100001, DefaultPscConnectionStatus: ForwardingRuleStatusPending,
	}
}

func (f *FakeService) GetOrCreateAddress(ctx context.Context, spec AddressSpec) (*Address, error) {
	if err := validateAddressSpec(spec); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.GetOrCreateAddressErr != nil {
		return nil, f.GetOrCreateAddressErr
	}
	key := spec.Project + "/" + spec.Region + "/" + spec.Name
	if existing, ok := f.Addresses[key]; ok {
		if err := validateExistingAddress(existing, spec); err != nil {
			return nil, err
		}
		cp := *existing
		return &cp, nil
	}
	ip := spec.RequestedIP
	if ip == "" {
		ip = fmt.Sprintf("10.10.0.%d", f.nextIPOctet)
		f.nextIPOctet++
	}
	addr := &Address{
		Name: spec.Name, IP: ip, Subnetwork: spec.Subnetwork, Description: spec.Owner,
		AddressType: addressTypeInternal, Purpose: addressPurposeGCEEndpoint,
		SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/addresses/%s", spec.Project, spec.Region, spec.Name),
	}
	f.Addresses[key] = addr
	cp := *addr
	return &cp, nil
}

func (f *FakeService) GetOrCreatePSCForwardingRule(ctx context.Context, spec PSCForwardingRuleSpec) (*ForwardingRule, error) {
	if err := validatePSCForwardingRuleSpec(spec); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.GetOrCreatePSCForwardingRuleErr != nil {
		return nil, f.GetOrCreatePSCForwardingRuleErr
	}
	prefix := spec.Project + "/" + spec.Region + "/"
	key := prefix + spec.Name
	if existing, ok := f.ForwardingRules[key]; ok {
		if err := validateExistingForwardingRule(existing, spec); err != nil {
			return nil, err
		}
		cp := *existing
		return &cp, nil
	}
	ipAddr := spec.Address
	matched := false
	for k, a := range f.Addresses {
		if strings.HasPrefix(k, prefix) && fakeAddressMatches(a, spec.Address) {
			ipAddr = a.IP
			matched = true
			break
		}
	}
	if !matched && spec.ExpectedIP != "" {
		ipAddr = spec.ExpectedIP
	}
	st := f.DefaultPscConnectionStatus
	if st == "" {
		st = ForwardingRuleStatusPending
	}
	connID := fmt.Sprintf("%d", f.nextConnID)
	f.nextConnID++
	fr := &ForwardingRule{
		Name: spec.Name, IPAddress: ipAddr, Target: spec.TargetServiceAttachment, Network: spec.Network,
		Description: spec.Owner, PscConnectionID: connID, PscConnectionStatus: st,
	}
	f.ForwardingRules[key] = fr
	cp := *fr
	return &cp, nil
}

func fakeAddressMatches(a *Address, ref string) bool {
	if a == nil || ref == "" {
		return false
	}
	return (a.SelfLink != "" && a.SelfLink == ref) ||
		(a.IP != "" && a.IP == ref) ||
		(a.Name != "" && a.Name == ref) ||
		resourcesMatch(a.SelfLink, ref, "regions", "addresses")
}

func (f *FakeService) GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.GetForwardingRuleErr != nil {
		return nil, f.GetForwardingRuleErr
	}
	fr, ok := f.ForwardingRules[project+"/"+region+"/"+name]
	if !ok {
		return nil, &googleapi.Error{Code: http.StatusNotFound, Message: name + " not found", Errors: []googleapi.ErrorItem{{Reason: "notFound"}}}
	}
	cp := *fr
	return &cp, nil
}

func (f *FakeService) DeleteAddress(ctx context.Context, project, region, name, expectedOwner string) error {
	if err := requireFields(project, region, name, expectedOwner); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteAddressErr != nil {
		return f.DeleteAddressErr
	}
	f.DeleteAddressCalls++
	prefix := project + "/" + region + "/"
	key := prefix + name
	existing, ok := f.Addresses[key]
	if !ok {
		return nil
	}
	if existing.Description != expectedOwner {
		return ownerMismatchErr("address", name, project, region, existing.Description, expectedOwner)
	}
	for k, fr := range f.ForwardingRules {
		if strings.HasPrefix(k, prefix) && ((existing.IP != "" && fr.IPAddress == existing.IP) || (existing.SelfLink != "" && fr.IPAddress == existing.SelfLink)) {
			return &googleapi.Error{Code: http.StatusBadRequest, Message: fmt.Sprintf("address %s is in use by forwarding rule %s", name, fr.Name), Errors: []googleapi.ErrorItem{{Reason: "resourceInUseByAnotherResource"}}}
		}
	}
	delete(f.Addresses, key)
	f.DeleteLog = append(f.DeleteLog, "addr:"+name)
	return nil
}

func (f *FakeService) DeleteForwardingRule(ctx context.Context, project, region, name, expectedOwner string) error {
	if err := requireFields(project, region, name, expectedOwner); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteForwardingRuleErr != nil {
		return f.DeleteForwardingRuleErr
	}
	f.DeleteForwardingRuleCalls++
	key := project + "/" + region + "/" + name
	existing, ok := f.ForwardingRules[key]
	if !ok {
		return nil
	}
	if existing.Description != expectedOwner {
		return ownerMismatchErr("forwarding rule", name, project, region, existing.Description, expectedOwner)
	}
	delete(f.ForwardingRules, key)
	f.DeleteLog = append(f.DeleteLog, "fr:"+name)
	return nil
}
