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

// NodePresence indicates which dra.net attributes are reported anywhere on the node.
// Used for cluster-agnostic filtering: Janus H200 lacks ipv4/state entirely (expected),
// Fire B200 reports them on 7/8 peers (missing on e9-00-0 is fault). CEL can reference
// node.hasIpv4 / node.hasState to make optional checks cluster-agnostic.
type NodePresence struct {
	HasIPv4      bool
	HasState     bool
	HasIfName    bool
	HasIsSriovVf bool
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

// Match evaluates a CEL expression against device attributes.
// The expression receives a "device" variable with nested attribute access:
//
//	device.attributes["dra.net"].rdma == true
//	device.attributes["dra.net"].ipv4.startsWith("10.0.")
//
// We flatten this to: device.attributes is a map[string]any where keys are
// domain/attrName and values are the Go primitives.
func (f *CELFilter) Match(expression string, attrs map[string]resourceapi.DeviceAttribute) bool {
	return f.MatchWithNode(expression, attrs, nil)
}

// MatchWithNode evaluates CEL with additional node-level presence info.
// If nodePresence is nil, node variable is empty (backward compat: has(node.hasIpv4)==false).
// Cluster-agnostic example:
//   device.attributes["dra.net"].rdma == true &&
//   (!node.hasState || device.attributes["dra.net"].state == "up") &&
//   (!node.hasIpv4 || has(device.attributes["dra.net"].ipv4) && device.attributes["dra.net"].ipv4 != "")
//   Janus (node.hasIpv4==false) → ipv4 check skipped → 8/8 pass.
//   Fire  (node.hasIpv4==true ) → ipv4 required → bad e9-00-0 filtered → 7/8.
func (f *CELFilter) MatchWithNode(expression string, attrs map[string]resourceapi.DeviceAttribute, nodePresence *NodePresence) bool {
	prog, err := f.getProgram(expression)
	if err != nil {
		klog.V(2).InfoS("cel: compile failed", "expression", expression, "err", err)
		return false
	}

	deviceMap := buildDeviceMap(attrs)
	nodeMap := buildNodeMap(nodePresence)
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

func buildNodeMap(presence *NodePresence) map[string]interface{} {
	if presence == nil {
		return map[string]interface{}{
			"hasIpv4":      false,
			"hasState":     false,
			"hasIfName":    false,
			"hasIsSriovVf": false,
		}
	}
	return map[string]interface{}{
		"hasIpv4":      presence.HasIPv4,
		"hasState":     presence.HasState,
		"hasIfName":    presence.HasIfName,
		"hasIsSriovVf": presence.HasIsSriovVf,
	}
}

// Ensure ref.Val interface is not needed — cel-go handles Go native types.
var _ ref.Val = nil // compile check that cel-go is importable
