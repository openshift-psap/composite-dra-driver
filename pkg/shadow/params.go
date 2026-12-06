// Copyright 2026 Red Hat, LLC. and/or its affiliates
// SPDX-License-Identifier: Apache-2.0

package shadow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"text/template"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"
)

// DeviceParamsResolver resolves opaque driver params for shadow claims
// from an externally-maintained ConfigMap file.
type DeviceParamsResolver struct {
	nodeName   string
	nodeLabels map[string]string
	sources    map[string]*sourceParamsConfig
}

type sourceParamsConfig struct {
	optional       bool
	paramsTemplate *template.Template
	entries        []paramEntry
	overrides      []overrideEntry
}

type attributeMatcher struct {
	Prefix string `json:"prefix,omitempty"`
	Exact  string `json:"exact,omitempty"`
}

type paramEntry struct {
	Match  map[string]attributeMatcher `json:"match,omitempty"`
	Values map[string]interface{}      `json:"values,omitempty"`
}

type overrideEntry struct {
	NodeSelector map[string]string `json:"nodeSelector"`
	Entries      []paramEntry      `json:"entries"`
}

type sourceParamsYAML struct {
	Optional  bool            `json:"optional,omitempty"`
	Params    string          `json:"params"`
	Entries   []paramEntry    `json:"entries"`
	Overrides []overrideEntry `json:"overrides,omitempty"`
}

type templateData struct {
	PairOrdinal int
	NodeName    string
	DeviceName  string
	SourceName  string
}

func NewDeviceParamsResolver(path, nodeName string, nodeLabels map[string]string) (*DeviceParamsResolver, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read device params file %s: %w", path, err)
	}

	var raw map[string]sourceParamsYAML
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse device params file: %w", err)
	}

	sources := make(map[string]*sourceParamsConfig, len(raw))
	for name, sp := range raw {
		funcMap := template.FuncMap{
			"device":  func(key string) interface{} { return nil },
			"network": networkCIDR,
		}
		tmpl, err := template.New(name).Option("missingkey=error").Funcs(funcMap).Parse(sp.Params)
		if err != nil {
			return nil, fmt.Errorf("parse template for source %q: %w", name, err)
		}
		sources[name] = &sourceParamsConfig{
			optional:       sp.Optional,
			paramsTemplate: tmpl,
			entries:        sp.Entries,
			overrides:      sp.Overrides,
		}
	}

	return &DeviceParamsResolver{
		nodeName:   nodeName,
		nodeLabels: nodeLabels,
		sources:    sources,
	}, nil
}

// ResolveForDevice returns opaque params JSON. An absent source, or an explicitly
// optional source with no matching entry, needs no config and returns (nil, nil).
// Configured sources otherwise fail closed so transient inventory cannot silently
// turn a configured allocation into a device-only allocation.
func (r *DeviceParamsResolver) ResolveForDevice(
	sourceName string,
	attrs map[string]resourceapi.DeviceAttribute,
	pairOrdinal int,
) ([]byte, error) {
	src, ok := r.sources[sourceName]
	if !ok {
		return nil, nil
	}

	baseValues, matched := r.findMatchingEntry(src.entries, attrs)
	if !matched {
		if src.optional {
			return nil, nil
		}
		return nil, fmt.Errorf("source %q: no matching parameter entry (%s)", sourceName, matchDiagnostics(src.entries, attrs))
	}

	merged := copyValues(baseValues)

	for _, override := range src.overrides {
		if !matchesNodeSelector(override.NodeSelector, r.nodeLabels) {
			continue
		}
		overrideValues := r.findMatchingEntryByMatch(override.Entries, attrs, src.entries)
		if overrideValues != nil {
			for k, v := range overrideValues {
				merged[k] = v
			}
		}
	}

	deviceFunc := func(key string) (interface{}, error) {
		attr, ok := attrs[key]
		if !ok {
			return nil, fmt.Errorf("missing device attribute %q", key)
		}
		if attr.StringValue != nil {
			return *attr.StringValue, nil
		}
		if attr.IntValue != nil {
			return *attr.IntValue, nil
		}
		if attr.BoolValue != nil {
			return *attr.BoolValue, nil
		}
		return nil, fmt.Errorf("unsupported device attribute %q", key)
	}

	tmpl, err := src.paramsTemplate.Clone()
	if err != nil {
		return nil, fmt.Errorf("source %q: clone parameter template: %w", sourceName, err)
	}
	tmpl.Funcs(template.FuncMap{
		"device":  deviceFunc,
		"network": networkCIDR,
	})

	td := buildTemplateData(merged, pairOrdinal, r.nodeName, sourceName)

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, td); err != nil {
		// text/template errors can embed configured values (for example, a
		// string passed to range). This error reaches logs and claim Events.
		return nil, fmt.Errorf("source %q: parameter template execution failed", sourceName)
	}

	if !json.Valid(buf.Bytes()) {
		return nil, fmt.Errorf("source %q: parameter template rendered invalid JSON", sourceName)
	}
	return buf.Bytes(), nil
}

func (r *DeviceParamsResolver) findMatchingEntry(entries []paramEntry, attrs map[string]resourceapi.DeviceAttribute) (map[string]interface{}, bool) {
	for _, entry := range entries {
		if matchesDevice(entry.Match, attrs) {
			return entry.Values, true
		}
	}
	return nil, false
}

// Report only attributes used for matching, never opaque parameter values.
func matchDiagnostics(entries []paramEntry, attrs map[string]resourceapi.DeviceAttribute) string {
	keys := map[string]bool{}
	for _, entry := range entries {
		for key := range entry.Match {
			keys[key] = true
		}
	}
	var details []string
	for key := range keys {
		value, ok := getAttrString(attrs, key)
		if !ok {
			details = append(details, key+"=<missing or unsupported>")
		} else {
			details = append(details, fmt.Sprintf("%s=%q", key, value))
		}
	}
	sort.Strings(details)
	return strings.Join(details, ", ")
}

// findMatchingEntryByMatch finds override entries that match the same device,
// linking back to base entries by matching the same device attributes.
func (r *DeviceParamsResolver) findMatchingEntryByMatch(overrideEntries []paramEntry, attrs map[string]resourceapi.DeviceAttribute, _ []paramEntry) map[string]interface{} {
	for _, entry := range overrideEntries {
		if matchesDevice(entry.Match, attrs) {
			return entry.Values
		}
	}
	return nil
}

func matchesDevice(match map[string]attributeMatcher, attrs map[string]resourceapi.DeviceAttribute) bool {
	if len(match) == 0 {
		return true
	}
	for attrKey, matcher := range match {
		attrVal, ok := getAttrString(attrs, attrKey)
		if !ok {
			return false
		}
		if matcher.Prefix != "" && !strings.HasPrefix(attrVal, matcher.Prefix) {
			return false
		}
		if matcher.Exact != "" && attrVal != matcher.Exact {
			return false
		}
	}
	return true
}

func getAttrString(attrs map[string]resourceapi.DeviceAttribute, key string) (string, bool) {
	attr, ok := attrs[key]
	if !ok {
		return "", false
	}
	if attr.StringValue != nil {
		return *attr.StringValue, true
	}
	if attr.IntValue != nil {
		return fmt.Sprintf("%d", *attr.IntValue), true
	}
	if attr.BoolValue != nil {
		return fmt.Sprintf("%t", *attr.BoolValue), true
	}
	return "", false
}

func matchesNodeSelector(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func copyValues(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// buildTemplateData creates the template execution context.
// External values are set as top-level fields via a map so templates
// can access them as {{.Gateway}}, {{.Table}}, etc.
func buildTemplateData(values map[string]interface{}, pairOrdinal int, nodeName, sourceName string) map[string]interface{} {
	data := make(map[string]interface{}, len(values)+4)
	for k, v := range values {
		data[k] = v
	}
	data["PairOrdinal"] = pairOrdinal
	data["NodeName"] = nodeName
	data["SourceName"] = sourceName
	return data
}

// networkCIDR extracts the network CIDR from an IP/mask string.
// e.g., "172.16.1.1/24" → "172.16.1.0/24"
func networkCIDR(ipCIDR string) string {
	_, ipNet, err := net.ParseCIDR(ipCIDR)
	if err != nil {
		klog.V(2).InfoS("params: networkCIDR parse failed", "expression", ipCIDR, "err", err)
		return ipCIDR
	}
	return ipNet.String()
}
