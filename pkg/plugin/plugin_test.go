// Copyright 2026 Red Hat, LLC. and/or its affiliates
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"

	"github.com/openshift-psap/composite-dra-driver/pkg/shadow"
	"github.com/openshift-psap/composite-dra-driver/pkg/store"
)

type testDriver struct {
	drapbv1.UnimplementedDRAPluginServer
	mu               sync.Mutex
	failUnprepareUID string
	unprepareUIDs    []string
}

func (*testDriver) NodePrepareResources(_ context.Context, req *drapbv1.NodePrepareResourcesRequest) (*drapbv1.NodePrepareResourcesResponse, error) {
	resp := &drapbv1.NodePrepareResourcesResponse{Claims: map[string]*drapbv1.NodePrepareResourceResponse{}}
	for _, claim := range req.Claims {
		resp.Claims[claim.Uid] = &drapbv1.NodePrepareResourceResponse{}
	}
	return resp, nil
}

func (d *testDriver) NodeUnprepareResources(_ context.Context, req *drapbv1.NodeUnprepareResourcesRequest) (*drapbv1.NodeUnprepareResourcesResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	resp := &drapbv1.NodeUnprepareResourcesResponse{Claims: map[string]*drapbv1.NodeUnprepareResourceResponse{}}
	for _, claim := range req.Claims {
		resp.Claims[claim.Uid] = &drapbv1.NodeUnprepareResourceResponse{}
		d.unprepareUIDs = append(d.unprepareUIDs, claim.Uid)
		if claim.Uid == d.failUnprepareUID {
			resp.Claims[claim.Uid].Error = "injected unprepare failure"
		}
	}
	return resp, nil
}

func newPrepareFixture(t *testing.T, params string, drivers ...*testDriver) (*CompositePlugin, *fake.Clientset, *resourceapi.ResourceClaim) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "params.yaml")
	if err := os.WriteFile(path, []byte(params), 0600); err != nil {
		t.Fatal(err)
	}
	resolver, err := shadow.NewDeviceParamsResolver(path, "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	driver := &testDriver{}
	if len(drivers) != 0 {
		driver = drivers[0]
	}
	drapbv1.RegisterDRAPluginServer(server, driver)
	go server.Serve(listener)
	t.Cleanup(func() { server.Stop(); listener.Close() })
	conn, err := grpc.NewClient("passthrough:///test",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	client := fake.NewClientset()
	// The fake API does not assign UIDs; cleanup must exercise real identities.
	var nextUID atomic.Uint64
	client.PrependReactor("create", "resourceclaims", func(action clienttesting.Action) (bool, runtime.Object, error) {
		claim := action.(clienttesting.CreateAction).GetObject().(*resourceapi.ResourceClaim)
		claim.UID = types.UID(fmt.Sprintf("shadow-%d", nextUID.Add(1)))
		return false, nil, nil
	})
	gc := NewGRPCClient("")
	gc.conns["gpu.test"] = conn
	gc.conns["nic.test"] = conn
	p := NewCompositePlugin("composite.test", store.NewDeviceStore(),
		shadow.NewClaimManager(client.ResourceV1(), "composite.test"),
		resolver, gc, nil, record.NewFakeRecorder(100))
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pair", Namespace: "test", UID: types.UID("pair-uid")},
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
				{Driver: "composite.test", Pool: "node", Device: "pair", Request: "pair"},
			}},
		}},
	}
	return p, client, claim
}

const nicParams = `
nic:
  params: '{"interface":{"name":"net{{.PairOrdinal}}","addresses":["{{device "dra.net/ipv4"}}"]}}'
  entries:
    - match:
        dra.net/ipv4:
          prefix: "10.7."
      values: {}
`

func replaceInventory(p *CompositePlugin, ip string) {
	attrs := map[string]resourceapi.DeviceAttribute{}
	if ip != "" {
		attrs["dra.net/ipv4"] = resourceapi.DeviceAttribute{StringValue: &ip}
	}
	p.deviceStore.ReplaceAll(map[string]*store.DeviceMapping{
		"node/pair": {CompositionName: "gpu-nic", Members: []store.DeviceMember{
			{SourceName: "gpu", Driver: "gpu.test", Pool: "node", Device: "gpu", DeviceClassName: "gpu"},
			{SourceName: "nic", Driver: "nic.test", Pool: "node", Device: "nic", DeviceClassName: "nic", Attributes: attrs},
		}},
	})
}

func TestPrepareInventoryTransition(t *testing.T) {
	for _, invalidIP := range []string{"", "192.168.0.1/24"} {
		t.Run("invalid-"+invalidIP, func(t *testing.T) {
			p, client, claim := newPrepareFixture(t, nicParams)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for i, ip := range []string{"10.7.0.4/16", invalidIP, "10.7.0.5/16"} {
				replaceInventory(p, ip)
				client.ClearActions()
				results, err := p.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
				if err != nil {
					t.Fatal(err)
				}
				result := results[claim.UID]
				if i == 1 {
					if result.Err == nil {
						t.Fatal("required NIC parameters missing but preparation succeeded")
					}
					if !strings.Contains(result.Err.Error(), "dra.net/ipv4") {
						t.Fatalf("missing match diagnostic: %v", result.Err)
					}
					if len(client.Actions()) != 0 {
						t.Fatalf("parameter failure must precede all shadow operations: %v", client.Actions())
					}
					continue
				}
				if result.Err != nil {
					t.Fatal(result.Err)
				}
				shadows, err := client.ResourceV1().ResourceClaims(claim.Namespace).List(ctx, metav1.ListOptions{})
				if err != nil || len(shadows.Items) != 2 {
					t.Fatalf("expected GPU and NIC shadows: %v, %v", shadows, err)
				}
				for _, s := range shadows.Items {
					config := s.Status.Allocation.Devices.Config
					if s.Status.Allocation.Devices.Results[0].Driver == "nic.test" {
						if len(config) != 1 || !strings.Contains(string(config[0].Opaque.Parameters.Raw), ip) {
							t.Fatalf("NIC configuration must use current IP %s: %v", ip, config)
						}
					} else if len(config) != 0 {
						t.Fatal("unconfigured GPU received parameters")
					}
				}
				if err := p.unprepareClaim(ctx, kubeletplugin.NamespacedObject{
					NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}, UID: claim.UID,
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPrepareOptionalDeviceOnly(t *testing.T) {
	for _, params := range []string{"{}", strings.Replace(nicParams, "nic:", "nic:\n  optional: true", 1)} {
		p, client, claim := newPrepareFixture(t, params)
		replaceInventory(p, "")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := p.prepareClaim(ctx, claim); err != nil {
			t.Fatal(err)
		}
		shadows, err := client.ResourceV1().ResourceClaims(claim.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil || len(shadows.Items) != 2 {
			t.Fatalf("expected device-only shadows: %v, %v", shadows, err)
		}
		for _, s := range shadows.Items {
			if len(s.Status.Allocation.Devices.Config) != 0 {
				t.Fatal("device-only shadow received parameters")
			}
		}
	}
}

func TestPrepareExistingShadowConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name        string
		config      []byte
		wantFailure bool
	}{
		{"missing", nil, true},
		{"stale", []byte(`{"interface":{"name":"net0","addresses":["10.7.0.99/16"]}}`), true},
		{"equivalent", []byte(`{ "interface": { "addresses": ["10.7.0.4/16"], "name": "net0" } }`), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, client, claim := newPrepareFixture(t, nicParams)
			replaceInventory(p, "10.7.0.4/16")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			member := p.deviceStore.Get("node", "pair").Members[1]
			if _, err := p.claimMgr.Create(ctx, claim, &member, "pair", tt.config); err != nil {
				t.Fatal(err)
			}
			_, err := p.prepareClaim(ctx, claim)
			if (err != nil) != tt.wantFailure {
				t.Fatalf("prepare error=%v, want failure=%v", err, tt.wantFailure)
			}
			if tt.wantFailure {
				shadows, err := client.ResourceV1().ResourceClaims(claim.Namespace).List(ctx, metav1.ListOptions{})
				if err != nil || len(shadows.Items) != 0 {
					t.Fatalf("partial prepare leaked shadows: %v, %v", shadows, err)
				}
				if _, err := p.prepareClaim(ctx, claim); err != nil {
					t.Fatalf("retry failed: %v", err)
				}
			}
		})
	}
}

func TestPrepareTemplateErrorDoesNotExposeValues(t *testing.T) {
	const secret = "sensitive-config-sentinel"
	p, client, claim := newPrepareFixture(t, `
nic:
  params: '{{range .CrossRails}}{{.}}{{end}}'
  entries:
    - values:
        CrossRails: "`+secret+`"
`)
	replaceInventory(p, "10.7.0.4/16")
	_, err := p.prepareClaim(context.Background(), claim)
	if err == nil || !strings.Contains(err.Error(), "template execution failed") {
		t.Fatalf("expected sanitized template error: %v", err)
	}
	for _, want := range []string{"nic", "nic.test/node/nic"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing identity %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("preparation error leaked configured value: %v", err)
	}
	recorder := p.recorder.(*record.FakeRecorder)
	foundFailure := false
	for len(recorder.Events) > 0 {
		event := <-recorder.Events
		if strings.Contains(event, secret) {
			t.Fatalf("Event leaked configured value: %s", event)
		}
		if strings.Contains(event, "PrepareFailed") {
			foundFailure = true
		}
	}
	if !foundFailure || len(client.Actions()) != 0 {
		t.Fatal("expected failure Event with no shadow operations")
	}
}

func TestStaleShadowCleanupRetry(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, unprepare := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart=%t/unprepare=%t", restart, unprepare), func(t *testing.T) {
				driver := &testDriver{}
				p, client, claim := newPrepareFixture(t, nicParams, driver)
				path := filepath.Join(t.TempDir(), "state.db")
				state, err := store.NewStateStore(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { state.Close() }()
				p.stateStore = state
				replaceInventory(p, "10.7.0.4/16")
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				member := p.deviceStore.Get("node", "pair").Members[1]
				old, err := p.claimMgr.Create(ctx, claim, &member, "pair", nil)
				if err != nil {
					t.Fatal(err)
				}
				driver.mu.Lock()
				driver.failUnprepareUID = old.UID
				driver.mu.Unlock()
				if _, err := p.prepareClaim(ctx, claim); err == nil || !strings.Contains(err.Error(), "injected unprepare failure") {
					t.Fatalf("expected propagated cleanup error: %v", err)
				}
				existing, err := client.ResourceV1().ResourceClaims(old.Namespace).Get(ctx, old.Name, metav1.GetOptions{})
				if err != nil || string(existing.UID) != old.UID {
					t.Fatalf("failed unprepare lost shadow: %v, %v", existing, err)
				}
				stored, err := state.GetShadows(string(claim.UID))
				if err != nil || stored == nil || !stored.CleanupPending {
					t.Fatalf("missing durable pending cleanup: %v, %v", stored, err)
				}
				foundUID := false
				for _, entry := range stored.Shadows {
					foundUID = foundUID || entry.UID == old.UID
				}
				if !foundUID {
					t.Fatal("old UID missing from durable cleanup")
				}
				if restart {
					if err := state.Close(); err != nil {
						t.Fatal(err)
					}
					state, err = store.NewStateStore(path)
					if err != nil {
						t.Fatal(err)
					}
					p = NewCompositePlugin(p.driverName, p.deviceStore, p.claimMgr, p.paramsResolver,
						p.grpcClient, state, p.recorder)
				}
				retry := func() error {
					if unprepare {
						return p.unprepareClaim(ctx, kubeletplugin.NamespacedObject{
							NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}, UID: claim.UID,
						})
					}
					_, err := p.prepareClaim(ctx, claim)
					return err
				}
				client.ClearActions()
				if err := retry(); err == nil {
					t.Fatal("retry must remain blocked while old UID cannot unprepare")
				}
				for _, action := range client.Actions() {
					if action.GetVerb() == "create" {
						t.Fatal("created replacement before old UID cleanup")
					}
				}
				driver.mu.Lock()
				driver.failUnprepareUID = ""
				driver.mu.Unlock()
				if unprepare {
					// Cleanup must not depend on the current mapping.
					p.deviceStore.ReplaceAll(nil)
				} else {
					replaceInventory(p, "10.7.0.5/16")
				}
				if err := retry(); err != nil {
					t.Fatalf("recovery failed: %v", err)
				}
				driver.mu.Lock()
				oldCalls := 0
				for _, uid := range driver.unprepareUIDs {
					if uid == old.UID {
						oldCalls++
					}
				}
				driver.mu.Unlock()
				if oldCalls != 3 {
					t.Fatalf("expected three unprepare attempts for old UID, got %d", oldCalls)
				}
				stored, err = state.GetShadows(string(claim.UID))
				if err != nil || (stored != nil && stored.CleanupPending) {
					t.Fatalf("pending cleanup not cleared: %v, %v", stored, err)
				}
				if unprepare {
					shadows, err := client.ResourceV1().ResourceClaims(old.Namespace).List(ctx, metav1.ListOptions{})
					if err != nil || len(shadows.Items) != 0 || stored != nil {
						t.Fatalf("unprepare leaked shadow/state: %v, %v, %v", shadows, stored, err)
					}
				} else {
					current, err := client.ResourceV1().ResourceClaims(old.Namespace).Get(ctx, old.Name, metav1.GetOptions{})
					if err != nil || string(current.UID) == old.UID {
						t.Fatalf("expected new shadow UID: %v, %v", current, err)
					}
				}
			})
		}
	}
}
