// Copyright 2026 Red Hat, LLC. and/or its affiliates
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	stderrors "errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/openshift-psap/composite-dra-driver/pkg/metrics"
	"github.com/openshift-psap/composite-dra-driver/pkg/shadow"
	"github.com/openshift-psap/composite-dra-driver/pkg/store"
)

// CompositePlugin implements kubeletplugin.DRAPlugin for the composite driver.
type CompositePlugin struct {
	driverName     string
	deviceStore    *store.DeviceStore
	claimMgr       *shadow.ClaimManager
	paramsResolver *shadow.DeviceParamsResolver
	grpcClient     *GRPCClient
	stateStore     *store.StateStore
	recorder       record.EventRecorder

	mu             sync.Mutex
	shadowClaims   map[types.UID][]shadowRecord
	cleanupPending map[types.UID]bool
}

type shadowRecord struct {
	driverName  string
	composition string
	info        *shadow.ShadowClaimInfo
}

var _ kubeletplugin.DRAPlugin = (*CompositePlugin)(nil)

func NewCompositePlugin(
	driverName string,
	deviceStore *store.DeviceStore,
	claimMgr *shadow.ClaimManager,
	paramsResolver *shadow.DeviceParamsResolver,
	grpcClient *GRPCClient,
	stateStore *store.StateStore,
	recorder record.EventRecorder,
) *CompositePlugin {
	p := &CompositePlugin{
		driverName:     driverName,
		deviceStore:    deviceStore,
		claimMgr:       claimMgr,
		paramsResolver: paramsResolver,
		grpcClient:     grpcClient,
		stateStore:     stateStore,
		recorder:       recorder,
		shadowClaims:   make(map[types.UID][]shadowRecord),
		cleanupPending: make(map[types.UID]bool),
	}

	if stateStore != nil {
		p.restoreFromState()
	}

	return p
}

func (p *CompositePlugin) PrepareResourceClaims(
	ctx context.Context,
	claims []*resourceapi.ResourceClaim,
) (map[types.UID]kubeletplugin.PrepareResult, error) {
	results := make(map[types.UID]kubeletplugin.PrepareResult)
	for _, claim := range claims {
		devices, err := p.prepareClaim(ctx, claim)
		results[claim.UID] = kubeletplugin.PrepareResult{Devices: devices, Err: err}
	}
	return results, nil
}

func (p *CompositePlugin) UnprepareResourceClaims(
	ctx context.Context,
	claims []kubeletplugin.NamespacedObject,
) (map[types.UID]error, error) {
	results := make(map[types.UID]error)
	for _, claim := range claims {
		results[claim.UID] = p.unprepareClaim(ctx, claim)
	}
	return results, nil
}

func (p *CompositePlugin) HandleError(ctx context.Context, err error, msg string) {
	runtime.HandleErrorWithContext(ctx, err, msg)
}

// memberWork holds the inputs and outputs for one member's parallel prepare.
type memberWork struct {
	pairIdx      int
	memberIdx    int
	member       store.DeviceMember
	allocResult  resourceapi.DeviceRequestAllocationResult
	opaqueConfig []byte

	shadow shadowRecord
	cdiIDs []string
	err    error
}

func (p *CompositePlugin) prepareClaim(
	ctx context.Context,
	claim *resourceapi.ResourceClaim,
) ([]kubeletplugin.Device, error) {
	prepareStart := time.Now()

	// Finish any failed prepare's cleanup using the recorded UIDs, before
	// consulting mutable inventory or creating replacement shadow claims.
	if _, err := p.retryPendingCleanup(ctx, claim); err != nil {
		return nil, err
	}

	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim %s/%s not allocated", claim.Namespace, claim.Name)
	}

	p.recorder.Eventf(claim, corev1.EventTypeNormal, "PrepareStarted", "Preparing composite resource claim")

	var composition string
	var work []*memberWork
	pairOrdinal := 0

	for _, allocResult := range claim.Status.Allocation.Devices.Results {
		if allocResult.Driver != p.driverName {
			continue
		}

		mapping := p.deviceStore.Get(allocResult.Pool, allocResult.Device)
		if mapping == nil {
			return nil, fmt.Errorf("unknown composite device %s/%s", allocResult.Pool, allocResult.Device)
		}
		if composition == "" {
			composition = mapping.CompositionName
		}

		for memberIdx, member := range mapping.Members {
			var opaqueConfig []byte
			if p.paramsResolver != nil {
				var err error
				opaqueConfig, err = p.paramsResolver.ResolveForDevice(member.SourceName, member.Attributes, pairOrdinal)
				if err != nil {
					metrics.DeviceParamsErrorsTotal.WithLabelValues(mapping.CompositionName).Inc()
					err = fmt.Errorf("resolve parameters for source %s device %s/%s/%s: %w",
						member.SourceName, member.Driver, member.Pool, member.Device, err)
					klog.ErrorS(err, "plugin: device parameter resolution failed",
						"namespace", claim.Namespace, "claim", claim.Name)
					p.recorder.Eventf(claim, corev1.EventTypeWarning, "PrepareFailed", "%v", err)
					// All members are resolved before any shadow creation or gRPC
					// prepare. Kubelet can retry using the next inventory snapshot.
					return nil, err
				}
			}
			work = append(work, &memberWork{
				pairIdx:      pairOrdinal,
				memberIdx:    memberIdx,
				member:       member,
				allocResult:  allocResult,
				opaqueConfig: opaqueConfig,
			})
		}
		pairOrdinal++
	}

	// Phase 1: Create all shadow claims in parallel
	shadowStart := time.Now()
	var wg sync.WaitGroup
	for _, w := range work {
		wg.Add(1)
		go func(w *memberWork) {
			defer wg.Done()
			shadowInfo, err := p.claimMgr.Create(ctx, claim, &w.member, w.allocResult.Request, w.opaqueConfig)
			if err != nil {
				if errors.IsAlreadyExists(err) {
					klog.V(2).InfoS("plugin: shadow claim already exists, fetching existing", "driver", w.member.Driver, "device", w.member.Device)
					shadowInfo, err = p.claimMgr.Get(ctx, claim, &w.member, w.allocResult.Request, w.opaqueConfig)
					if err != nil {
						if shadowInfo != nil {
							w.shadow = shadowRecord{driverName: w.member.Driver, composition: composition, info: shadowInfo}
						}
						w.err = fmt.Errorf("get existing shadow for %s/%s: %w", w.member.Driver, w.member.Device, err)
						return
					}
				} else {
					w.err = fmt.Errorf("create shadow for %s/%s: %w", w.member.Driver, w.member.Device, err)
					return
				}
			}
			w.shadow = shadowRecord{driverName: w.member.Driver, composition: composition, info: shadowInfo}
		}(w)
	}
	wg.Wait()

	metrics.PrepareShadowCreateDurationSeconds.WithLabelValues(composition).Observe(time.Since(shadowStart).Seconds())

	var shadows []shadowRecord
	var firstErr error
	for _, w := range work {
		if w.shadow.info != nil {
			shadows = append(shadows, w.shadow)
		}
		if w.err != nil && firstErr == nil {
			firstErr = w.err
			p.recorder.Eventf(claim, corev1.EventTypeWarning, "PrepareFailed",
				"Shadow claim creation failed for %s/%s: %v", w.member.Driver, w.member.Device, w.err)
		}
	}
	if firstErr != nil {
		return nil, stderrors.Join(firstErr, p.beginCleanup(ctx, claim, shadows))
	}

	// Phase 2: Call gRPC prepare on all underlying drivers in parallel
	grpcStart := time.Now()
	for _, w := range work {
		wg.Add(1)
		go func(w *memberWork) {
			defer wg.Done()
			resp, err := p.grpcClient.Prepare(ctx, w.shadow.driverName, w.shadow.info)
			if err != nil {
				metrics.GRPCErrorsTotal.WithLabelValues(composition, w.shadow.driverName).Inc()
				w.err = fmt.Errorf("prepare %s via gRPC: %w", w.shadow.driverName, err)
				return
			}
			for _, dev := range resp.Devices {
				w.cdiIDs = append(w.cdiIDs, dev.CdiDeviceIds...)
			}
		}(w)
	}
	wg.Wait()

	metrics.PrepareGRPCDurationSeconds.WithLabelValues(composition).Observe(time.Since(grpcStart).Seconds())

	for _, w := range work {
		if w.err != nil {
			p.recorder.Eventf(claim, corev1.EventTypeWarning, "PrepareFailed",
				"gRPC prepare failed for driver %s: %v", w.shadow.driverName, w.err)
			return nil, stderrors.Join(w.err, p.beginCleanup(ctx, claim, shadows))
		}
	}

	// Assemble results grouped by composite device
	devicesByPair := make(map[int]*kubeletplugin.Device)
	for _, w := range work {
		key := w.pairIdx
		dev, ok := devicesByPair[key]
		if !ok {
			dev = &kubeletplugin.Device{
				Requests:   []string{w.allocResult.Request},
				PoolName:   w.allocResult.Pool,
				DeviceName: w.allocResult.Device,
			}
			devicesByPair[key] = dev
		}
		dev.CDIDeviceIDs = append(dev.CDIDeviceIDs, w.cdiIDs...)
	}

	var allDevices []kubeletplugin.Device
	for i := 0; i < pairOrdinal; i++ {
		if dev, ok := devicesByPair[i]; ok {
			allDevices = append(allDevices, *dev)
		}
	}

	p.mu.Lock()
	p.shadowClaims[claim.UID] = shadows
	p.mu.Unlock()

	if err := p.persistShadows(claim, shadows, false); err != nil {
		klog.ErrorS(err, "plugin: persist shadow state failed", "uid", claim.UID)
	}

	elapsed := time.Since(prepareStart)
	metrics.PrepareDurationSeconds.WithLabelValues(composition).Observe(elapsed.Seconds())
	metrics.ClaimsActive.WithLabelValues(composition).Inc()
	metrics.ShadowClaimsActive.WithLabelValues(composition).Add(float64(len(shadows)))

	p.recorder.Eventf(claim, corev1.EventTypeNormal, "PrepareCompleted",
		"Prepared %d composite devices with %d shadow claims in %s", len(allDevices), len(shadows), elapsed.Round(time.Millisecond))

	klog.InfoS("plugin: prepared claim", "namespace", claim.Namespace, "claim", claim.Name, "compositeDevices", len(allDevices), "shadowClaims", len(shadows))

	return allDevices, nil
}

func (p *CompositePlugin) unprepareClaim(
	ctx context.Context,
	claim kubeletplugin.NamespacedObject,
) error {
	if pending, err := p.retryPendingCleanup(ctx, &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID},
	}); pending {
		return err
	}

	p.mu.Lock()
	shadows := p.shadowClaims[claim.UID]
	delete(p.shadowClaims, claim.UID)
	p.mu.Unlock()

	var errs []error
	shadowCount := len(shadows)
	for _, sr := range shadows {
		if err := p.grpcClient.Unprepare(ctx, sr.driverName, sr.info); err != nil {
			klog.ErrorS(err, "plugin: unprepare shadow failed", "driver", sr.driverName, "shadow", sr.info.Name)
			errs = append(errs, err)
		}
		if err := p.claimMgr.Delete(ctx, sr.info.Namespace, sr.info.Name); err != nil {
			klog.ErrorS(err, "plugin: delete shadow claim failed", "shadow", sr.info.Name)
			errs = append(errs, err)
		}
	}

	if len(shadows) == 0 {
		if err := p.claimMgr.DeleteForCompositeClaim(ctx, claim.Namespace, string(claim.UID)); err != nil {
			klog.ErrorS(err, "plugin: cleanup orphaned shadows failed", "uid", claim.UID)
		}
	}

	p.deleteShadowState(string(claim.UID))

	if len(errs) > 0 {
		return fmt.Errorf("%d errors during unprepare: %v", len(errs), errs)
	}

	if shadowCount > 0 {
		metrics.ClaimsActive.WithLabelValues(shadows[0].composition).Dec()
		metrics.ShadowClaimsActive.WithLabelValues(shadows[0].composition).Sub(float64(shadowCount))
	}

	claimRef := &corev1.ObjectReference{
		APIVersion: "resource.k8s.io/v1",
		Kind:       "ResourceClaim",
		Namespace:  claim.Namespace,
		Name:       claim.Name,
		UID:        claim.UID,
	}
	p.recorder.Eventf(claimRef, corev1.EventTypeNormal, "UnprepareCompleted",
		"Cleaned up %d shadow claims", shadowCount)

	klog.InfoS("plugin: unprepared claim", "namespace", claim.Namespace, "claim", claim.Name, "shadowClaims", shadowCount)
	return nil
}

func (p *CompositePlugin) cleanupShadows(ctx context.Context, shadows []shadowRecord) error {
	var errs []error
	for _, sr := range shadows {
		if err := p.grpcClient.Unprepare(ctx, sr.driverName, sr.info); err != nil {
			errs = append(errs, fmt.Errorf("unprepare shadow %s/%s (UID %s): %w",
				sr.info.Namespace, sr.info.Name, sr.info.UID, err))
			continue
		}
		if err := p.claimMgr.DeleteShadow(ctx, sr.info); err != nil {
			errs = append(errs, err)
		}
	}
	return stderrors.Join(errs...)
}

func (p *CompositePlugin) beginCleanup(ctx context.Context, claim *resourceapi.ResourceClaim, shadows []shadowRecord) error {
	if len(shadows) == 0 {
		return nil
	}
	p.mu.Lock()
	p.shadowClaims[claim.UID] = shadows
	p.cleanupPending[claim.UID] = true
	p.mu.Unlock()
	_, err := p.retryPendingCleanup(ctx, claim)
	return err
}

// Retain the full cleanup snapshot until all operations succeed. Unprepare is
// idempotent and UID-constrained deletion tolerates already-deleted shadows.
// Persist before attempting cleanup, so a restart cannot lose a prepared UID.
func (p *CompositePlugin) retryPendingCleanup(ctx context.Context, claim *resourceapi.ResourceClaim) (bool, error) {
	p.mu.Lock()
	pending := p.cleanupPending[claim.UID]
	shadows := p.shadowClaims[claim.UID]
	p.mu.Unlock()
	if !pending {
		return false, nil
	}
	if err := p.persistShadows(claim, shadows, true); err != nil {
		return true, fmt.Errorf("persist pending shadow cleanup: %w", err)
	}
	if err := p.cleanupShadows(ctx, shadows); err != nil {
		return true, fmt.Errorf("shadow cleanup pending: %w", err)
	}
	if p.stateStore != nil {
		if err := p.stateStore.DeleteShadows(string(claim.UID)); err != nil {
			return true, fmt.Errorf("delete pending shadow cleanup state: %w", err)
		}
	}
	p.mu.Lock()
	delete(p.cleanupPending, claim.UID)
	delete(p.shadowClaims, claim.UID)
	p.mu.Unlock()
	return true, nil
}

func (p *CompositePlugin) persistShadows(claim *resourceapi.ResourceClaim, shadows []shadowRecord, cleanupPending bool) error {
	if p.stateStore == nil {
		return nil
	}
	entries := make([]store.ShadowEntry, len(shadows))
	for i, sr := range shadows {
		entries[i] = store.ShadowEntry{
			DriverName:  sr.driverName,
			Namespace:   sr.info.Namespace,
			Name:        sr.info.Name,
			UID:         sr.info.UID,
			Composition: sr.composition,
		}
	}
	return p.stateStore.SaveShadows(store.ShadowRecord{
		CompositeClaimUID: string(claim.UID),
		Namespace:         claim.Namespace,
		Shadows:           entries,
		CleanupPending:    cleanupPending,
	})
}

func (p *CompositePlugin) deleteShadowState(compositeClaimUID string) {
	if p.stateStore == nil {
		return
	}
	if err := p.stateStore.DeleteShadows(compositeClaimUID); err != nil {
		klog.ErrorS(err, "plugin: delete shadow state failed", "uid", compositeClaimUID)
	}
}

func (p *CompositePlugin) restoreFromState() {
	records, err := p.stateStore.ListAll()
	if err != nil {
		klog.ErrorS(err, "plugin: restore state failed")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rec := range records {
		uid := types.UID(rec.CompositeClaimUID)
		var shadows []shadowRecord
		for _, entry := range rec.Shadows {
			shadows = append(shadows, shadowRecord{
				driverName:  entry.DriverName,
				composition: entry.Composition,
				info: &shadow.ShadowClaimInfo{
					Namespace: entry.Namespace,
					Name:      entry.Name,
					UID:       entry.UID,
				},
			})
		}
		p.shadowClaims[uid] = shadows
		if rec.CleanupPending {
			p.cleanupPending[uid] = true
		}
	}
	klog.InfoS("plugin: restored shadow claim records from state", "count", len(records))
}
