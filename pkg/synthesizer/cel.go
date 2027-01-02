// Copyright 2026 Red Hat, LLC. and/or its affiliates
// SPDX-License-Identifier: Apache-2.0

package synthesizer

import (
	"fmt"
	"sync"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
)

// CELFilter evaluates CEL expressions against device attributes.
// Compiled programs are cached for reuse.
type CELFilter struct {
	mu    sync.Mutex
	cache map[string]cel.Program
	env   *cel.Env
}

func NewCELFilter() (*CELFilter, error) {
	env, err := cel.NewEnv(
		cel.Variable("device", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("node", cel.MapType(cel.StringType, cel.DynType)),
	)
	if err != nil {
		return nil, fmt.Errorf("create CEL env: %w", err)
	}
	return &CELFilter{
		cache: make(map[string]cel.Program),
		env:   env,
	}, nil
}

// MatchWithNode evaluates CEL with both device and node presence.
// nodePresence is a map like {"hasIpv4": true, "hasIsSriovVf": true}.
func (f *CELFilter) MatchWithNode(expression string, attrs map[string]resourceapi.DeviceAttribute, nodePresence map[string]interface{}) bool {
	prog, err := f.getProgram(expression)
	if err != nil {
		klog.V(2).InfoS("cel: compile failed", "expression", expression, "err", err)
		return false
	}
	deviceMap := buildDeviceMap(attrs)
	nodeMap := nodePresence
	if nodeMap == nil {
		nodeMap = map[string]interface{}{}
	}
	out, _, err := prog.Eval(map[string]interface{}{
		"device": deviceMap,
		"node":   nodeMap,
	})
	if err != nil {
		klog.V(4).InfoS("cel: eval failed", "expression", expression, "err", err)
		return false
	}
	if out.Type() == types.BoolType {
		return out.Value().(bool)
	}
	return false
}

// ComputeNodePresence derives node-level presence from all source devices on the node.
// Only RDMA devices are considered for presence (ovn-k8s-mp0 has ipv4 but rdma==false
// and must not poison hasIpv4). Similarly hasState/hasIsSriovVf only consider RDMA.
// Fire has 10.0.0.4/16 real NICs with ipv4; Janus VFs have no ipv4/state.
func ComputeNodePresence(devicesBySource map[string][]SourceDevice) map[string]interface{} {
	hasIpv4 := false
	hasIsSriovVf := false
	hasState := false
	for _, devs := range devicesBySource {
		for _, d := range devs {
			// Only RDMA devices contribute to node presence
			if rdma, ok := d.Attributes["dra.net/rdma"]; !ok || rdma.BoolValue == nil || !*rdma.BoolValue {
				continue
			}
			if v, ok := d.Attributes["dra.net/ipv4"]; ok && v.StringValue != nil && *v.StringValue != "" {
				hasIpv4 = true
			}
			if v, ok := d.Attributes["dra.net/isSriovVf"]; ok && v.BoolValue != nil && *v.BoolValue {
				hasIsSriovVf = true
			}
			if _, ok := d.Attributes["dra.net/state"]; ok {
				hasState = true
			}
		}
	}
	return map[string]interface{}{
		"hasIpv4":      hasIpv4,
		"hasIsSriovVf": hasIsSriovVf,
		"hasState":     hasState,
	}
}

// Match evaluates a CEL expression against device attributes.
// The expression receives a "device" variable with nested attribute access:
//
//	device.attributes["dra.net"].rdma == true
//	device.attributes["dra.net"].ipv4.startsWith("10.0.")
//
// We flatten this to: device.attributes is a map[string]any where keys are
// domain/attrName and values are the Go primitives.
func (f *CELFilter) Match(expression string, attrs map[string]resourceapi.DeviceAttribute) bool {
	prog, err := f.getProgram(expression)
	if err != nil {
		klog.V(2).InfoS("cel: compile failed", "expression", expression, "err", err)
		return false
	}

	deviceMap := buildDeviceMap(attrs)
	out, _, err := prog.Eval(map[string]interface{}{
		"device": deviceMap,
	})
	if err != nil {
		klog.V(4).InfoS("cel: eval failed", "expression", expression, "err", err)
		return false
	}

	if out.Type() == types.BoolType {
		return out.Value().(bool)
	}
	return false
}

func (f *CELFilter) getProgram(expression string) (cel.Program, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if prog, ok := f.cache[expression]; ok {
		return prog, nil
	}

	ast, issues := f.env.Compile(expression)
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}

	prog, err := f.env.Program(ast)
	if err != nil {
		return nil, err
	}

	f.cache[expression] = prog
	return prog, nil
}

// buildDeviceMap builds the nested map structure for CEL evaluation.
// Converts: {"dra.net/rdma": bool(true), "dra.net/ipv4": string("10.0.0.5")}
// To: {"attributes": {"dra.net": {"rdma": true, "ipv4": "10.0.0.5"}}}
func buildDeviceMap(attrs map[string]resourceapi.DeviceAttribute) map[string]interface{} {
	attrsByDomain := make(map[string]map[string]interface{})

	for key, attr := range attrs {
		domain, name := splitAttrKey(key)
		if attrsByDomain[domain] == nil {
			attrsByDomain[domain] = make(map[string]interface{})
		}
		attrsByDomain[domain][name] = attrToValue(attr)
	}

	// Convert inner maps to ref.Val-compatible types
	domainMap := make(map[string]interface{}, len(attrsByDomain))
	for domain, inner := range attrsByDomain {
		domainMap[domain] = inner
	}

	return map[string]interface{}{
		"attributes": domainMap,
	}
}

func splitAttrKey(key string) (domain, name string) {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '/' {
			return key[:i], key[i+1:]
		}
	}
	return "", key
}

func attrToValue(attr resourceapi.DeviceAttribute) interface{} {
	if attr.BoolValue != nil {
		return *attr.BoolValue
	}
	if attr.StringValue != nil {
		return *attr.StringValue
	}
	if attr.IntValue != nil {
		return *attr.IntValue
	}
	return nil
}

// Ensure ref.Val interface is not needed — cel-go handles Go native types.
var _ ref.Val = nil // compile check that cel-go is importable
