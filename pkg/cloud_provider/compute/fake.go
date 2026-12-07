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
	"sync"

	"google.golang.org/api/googleapi"
)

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
	DefaultPscConnectionStatus      string
}

var _ Service = &FakeService{}

func NewFakeService() *FakeService {
	return &FakeService{
		Addresses:                  make(map[string]*Address),
		ForwardingRules:            make(map[string]*ForwardingRule),
		nextIPOctet:                10,
		nextConnID:                 100001,
		DefaultPscConnectionStatus: ForwardingRuleStatusAccepted,
	}
}

func (f *FakeService) GetOrCreateAddress(ctx context.Context, project, region, name, subnetwork, requestedIP, description string) (*Address, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.GetOrCreateAddressErr != nil {
		return nil, f.GetOrCreateAddressErr
	}
	key := project + "/" + region + "/" + name
	if existing, ok := f.Addresses[key]; ok {
		if err := validateExistingAddress(existing, requestedIP, description); err != nil {
			return nil, err
		}
		cp := *existing
		return &cp, nil
	}
	ip := requestedIP
	if ip == "" {
		ip = fmt.Sprintf("10.10.0.%d", f.nextIPOctet)
		f.nextIPOctet++
	}
	addr := &Address{
		Name: name, IP: ip, Subnetwork: subnetwork, Description: description,
		SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/addresses/%s", project, region, name),
	}
	f.Addresses[key] = addr
	cp := *addr
	return &cp, nil
}

func (f *FakeService) GetOrCreatePSCForwardingRule(ctx context.Context, project, region, name, address, targetServiceAttachment, network, description string) (*ForwardingRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.GetOrCreatePSCForwardingRuleErr != nil {
		return nil, f.GetOrCreatePSCForwardingRuleErr
	}
	key := project + "/" + region + "/" + name
	if existing, ok := f.ForwardingRules[key]; ok {
		if err := validateExistingForwardingRule(existing, targetServiceAttachment, description); err != nil {
			return nil, err
		}
		cp := *existing
		return &cp, nil
	}
	st := f.DefaultPscConnectionStatus
	if st == "" {
		st = ForwardingRuleStatusAccepted
	}
	connID := fmt.Sprintf("%d", f.nextConnID)
	f.nextConnID++
	fr := &ForwardingRule{
		Name: name, IPAddress: address, Target: targetServiceAttachment, Network: network,
		Description: description, PscConnectionID: connID, PscConnectionStatus: st,
	}
	f.ForwardingRules[key] = fr
	cp := *fr
	return &cp, nil
}

func (f *FakeService) GetForwardingRule(ctx context.Context, project, region, name string) (*ForwardingRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fr, ok := f.ForwardingRules[project+"/"+region+"/"+name]
	if !ok {
		return nil, &googleapi.Error{Code: http.StatusNotFound, Message: name + " not found", Errors: []googleapi.ErrorItem{{Reason: "notFound"}}}
	}
	cp := *fr
	return &cp, nil
}

func (f *FakeService) DeleteAddress(ctx context.Context, project, region, name, expectedDescription string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DeleteAddressCalls++
	key := project + "/" + region + "/" + name
	if existing, ok := f.Addresses[key]; ok && (expectedDescription == "" || existing.Description == expectedDescription) {
		delete(f.Addresses, key)
		f.DeleteLog = append(f.DeleteLog, "addr:"+name)
	}
	return nil
}

func (f *FakeService) DeleteForwardingRule(ctx context.Context, project, region, name, expectedDescription string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DeleteForwardingRuleCalls++
	key := project + "/" + region + "/" + name
	if existing, ok := f.ForwardingRules[key]; ok && (expectedDescription == "" || existing.Description == expectedDescription) {
		delete(f.ForwardingRules, key)
		f.DeleteLog = append(f.DeleteLog, "fr:"+name)
	}
	return nil
}
