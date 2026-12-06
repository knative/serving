/*
Copyright 2018 The Knative Authors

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

package kpa

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"

	nv1alpha1 "knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/ptr"
	pkgreconciler "knative.dev/pkg/reconciler"
	autoscalingv1alpha1 "knative.dev/serving/pkg/apis/autoscaling/v1alpha1"
	"knative.dev/serving/pkg/apis/serving"
	"knative.dev/serving/pkg/autoscaler/scaling"
	pareconciler "knative.dev/serving/pkg/client/injection/reconciler/autoscaling/v1alpha1/podautoscaler"
	"knative.dev/serving/pkg/metrics"
	areconciler "knative.dev/serving/pkg/reconciler/autoscaling"
	"knative.dev/serving/pkg/reconciler/autoscaling/config"
	"knative.dev/serving/pkg/reconciler/autoscaling/kpa/resources"
	anames "knative.dev/serving/pkg/reconciler/autoscaling/resources/names"
	resourceutil "knative.dev/serving/pkg/resources"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

const (
	noPrivateServiceName     = "No Private Service Name"
	noTrafficReason          = "NoTraffic"
	minActivators            = 2
	activationStartStatusKey = "autoscaling.internal.knative.dev/activation-start"
)

// podCounts keeps record of various numbers of pods
// for each revision.
type podCounts struct {
	want                     int
	ready                    int
	notReady                 int
	pending                  int
	terminating              int
	confirmedZeroBeforeScale bool
	scaleStartTime           time.Time
}

// Reconciler tracks PAs and right sizes the ScaleTargetRef based on the
// information from Deciders.
type Reconciler struct {
	*areconciler.Base

	podsLister corev1listers.PodLister
	deciders   resources.Deciders
	scaler     *scaler

	metricsMap sync.Map
}

// Check that our Reconciler implements the necessary interfaces.
var (
	_ pareconciler.Interface            = (*Reconciler)(nil)
	_ pkgreconciler.OnDeletionInterface = (*Reconciler)(nil)
)

// ReconcileKind implements Interface.ReconcileKind.
func (c *Reconciler) ReconcileKind(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) pkgreconciler.Event {
	ctx, cancel := context.WithTimeout(ctx, pkgreconciler.DefaultTimeout)
	defer cancel()

	logger := logging.FromContext(ctx)

	// We need the SKS object in order to optimize scale to zero
	// performance. It is OK if SKS is nil at this point.
	sksName := anames.SKS(pa.Name)
	sks, err := c.SKSLister.ServerlessServices(pa.Namespace).Get(sksName)
	if err != nil && !errors.IsNotFound(err) {
		logger.Warnw("Error retrieving SKS for Scaler", zap.Error(err))
	}

	// Having an SKS and its PrivateServiceName is a prerequisite for all upcoming steps.
	if sks == nil || sks.Status.PrivateServiceName == "" {
		// Before we can reconcile decider and get real number of activators
		// we start with default of 2.
		if _, err = c.ReconcileSKS(ctx, pa, nv1alpha1.SKSOperationModeProxy, minActivators); err != nil {
			return fmt.Errorf("error reconciling SKS: %w", err)
		}
		pa.Status.MarkSKSNotReady(noPrivateServiceName) // In both cases this is true.
		c.computeStatus(ctx, pa, podCounts{want: scaleUnknown}, logger)
		return nil
	}

	pa.Status.MetricsServiceName = sks.Status.PrivateServiceName
	decider, err := c.reconcileDecider(ctx, pa)
	if err != nil {
		return fmt.Errorf("error reconciling Decider: %w", err)
	}

	if err := c.ReconcileMetric(ctx, pa, resolveScrapeTarget(ctx, pa)); err != nil {
		return fmt.Errorf("error reconciling Metric: %w", err)
	}

	podCounter := resourceutil.NewPodAccessor(c.podsLister, pa.Namespace, pa.Labels[serving.RevisionLabelKey])
	confirmedZeroBeforeScale := c.hasConfirmedZeroScale(pa, podCounter)
	scaleStartTime := time.Now()

	// Get the appropriate current scale from the metric, and right size
	// the scaleTargetRef based on it.
	want, err := c.scaler.scale(ctx, pa, sks, decider.Status.DesiredScale)
	if err != nil {
		return fmt.Errorf("error scaling target: %w", err)
	}
	if want > 0 && pa.Status.IsScaleTargetInitialized() && pa.Status.IsInactive() && confirmedZeroBeforeScale {
		c.getOrCreateMetrics(pa).notePendingActivation(scaleStartTime)
	}

	mode := nv1alpha1.SKSOperationModeProxy

	switch {
	// If the want == -1 and PA is inactive that implies the autoscaler
	// has no knowledge of the revision (due to restart) but it was previously
	// scaled down (inactive). In this instance we want to remain in Proxy Mode
	case want == scaleUnknown && pa.Status.IsInactive():
		mode = nv1alpha1.SKSOperationModeProxy

	// We remove the activator from the serving path when
	// we want the revision's scale to be greater than 0
	// and we have excess burst capacity (>=0)
	case want > 0 && decider.Status.ExcessBurstCapacity >= 0:
		mode = nv1alpha1.SKSOperationModeServe
	}

	// Compare the desired and observed resources to determine our situation.
	ready, notReady, pending, terminating, err := podCounter.PodCountsByState()
	if err != nil {
		return fmt.Errorf("error getting pod counts: %w", err)
	}

	// Determine the amount of activators to put into the routing path.
	numActivators := computeNumActivators(ready, decider)

	logger.Infof("SKS should be in %s mode: want = %d, ebc = %d, #act's = %d PA Inactive? = %v",
		mode, want, decider.Status.ExcessBurstCapacity, numActivators,
		pa.Status.IsInactive())

	sks, err = c.ReconcileSKS(ctx, pa, mode, numActivators)
	if err != nil {
		return fmt.Errorf("error reconciling SKS: %w", err)
	}
	// Propagate service name.
	pa.Status.ServiceName = sks.Status.ServiceName

	// If SKS is not ready — ensure we're not becoming ready.
	if sks.IsReady() {
		logger.Debug("SKS is ready, marking SKS status ready")
		pa.Status.MarkSKSReady()
	} else {
		logger.Debug("SKS is not ready, marking SKS status not ready")
		pa.Status.MarkSKSNotReady(sks.Status.GetCondition(nv1alpha1.ServerlessServiceConditionReady).GetMessage())
	}

	logger.Infof("PA scale got=%d, want=%d, desiredPods=%d ebc=%d", ready, want,
		decider.Status.DesiredScale, decider.Status.ExcessBurstCapacity)

	pc := podCounts{
		want:                     int(want),
		ready:                    ready,
		notReady:                 notReady,
		pending:                  pending,
		terminating:              terminating,
		confirmedZeroBeforeScale: confirmedZeroBeforeScale,
		scaleStartTime:           scaleStartTime,
	}
	logger.Infof("Observed pod counts=%#v", pc)
	c.computeStatus(ctx, pa, pc, logger)
	return nil
}

// ObserveDeletion implements OnDeletionInterface.ObserveDeletion.
func (c *Reconciler) ObserveDeletion(ctx context.Context, key types.NamespacedName) error {
	c.deciders.Delete(ctx, key.Namespace, key.Name)

	m, ok := cast[*kpaMetrics](c.metricsMap.LoadAndDelete(key))
	if ok {
		m.OnDelete()
	}

	return nil
}

func (c *Reconciler) reconcileDecider(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) (*scaling.Decider, error) {
	desiredDecider := resources.MakeDecider(pa, config.FromContext(ctx).Autoscaler)
	decider, err := c.deciders.Get(ctx, desiredDecider.Namespace, desiredDecider.Name)
	if errors.IsNotFound(err) {
		decider, err = c.deciders.Create(ctx, desiredDecider)
		if err != nil {
			return nil, fmt.Errorf("error creating Decider: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("error fetching Decider: %w", err)
	}

	// Ignore status when reconciling
	desiredDecider.Status = decider.Status
	if !equality.Semantic.DeepEqual(desiredDecider, decider) {
		decider, err = c.deciders.Update(ctx, desiredDecider)
		if err != nil {
			return nil, fmt.Errorf("error updating decider: %w", err)
		}
	}
	return decider, nil
}

func (c *Reconciler) computeStatus(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler, pc podCounts, logger *zap.SugaredLogger) {
	//nolint:gosec // bound by 0 < x < max(int32)
	pa.Status.ActualScale = ptr.Int32(int32(pc.ready))

	// When the autoscaler just restarted, it does not yet have metrics and would change the desiredScale to -1 and moments
	// later back to the correct value. The following condition omits this.
	if pc.want == -1 && pa.Status.DesiredScale != nil && *pa.Status.DesiredScale >= 0 {
		logger.Debugf("Ignoring change of desiredScale from %d to %d", *pa.Status.DesiredScale, pc.want)
	} else {
		//nolint:gosec // bound by 0 < x < max(int32)
		pa.Status.DesiredScale = ptr.Int32(int32(pc.want))
	}

	wasInitialized := pa.Status.IsScaleTargetInitialized()
	wasInactive := pa.Status.IsInactive()
	persistedStart, hasPersistedStart := getActivationStart(pa)
	prevActive := pa.Status.GetCondition(autoscalingv1alpha1.PodAutoscalerConditionActive)
	wasQueued := prevActive != nil && prevActive.IsUnknown() && prevActive.Reason == "Queued"

	m := c.reportMetrics(pa, pc)
	if !wasInactive {
		m.pendingActivationStart = time.Time{}
	}
	minReady := activeThreshold(ctx, pa)
	computeActiveCondition(ctx, pa, pc)
	if pa.Status.IsScaleTargetInitialized() {
		switch {
		case pa.Status.IsInactive():
			clearActivationStart(pa)
			if pc.want == 0 || minReady == 0 {
				m.pendingActivationStart = time.Time{}
			}
		case pa.Status.IsActivating():
			switch {
			case wasInitialized && wasInactive && (pc.confirmedZeroBeforeScale || !m.pendingActivationStart.IsZero()):
				start := m.notePendingActivation(pc.scaleStartTime)
				setActivationStart(pa, start)
			case wasQueued && hasPersistedStart:
				setActivationStart(pa, persistedStart)
			default:
				clearActivationStart(pa)
			}
		case pa.Status.IsActive():
			clearActivationStart(pa)
			switch {
			case wasQueued && hasPersistedStart:
				m.RecordActivationDuration(ctx, activationKey(pa, persistedStart), time.Since(persistedStart))
			case wasInitialized && wasInactive && (pc.confirmedZeroBeforeScale || !m.pendingActivationStart.IsZero()):
				start := m.notePendingActivation(pc.scaleStartTime)
				m.RecordActivationDuration(ctx, activationKey(pa, start), time.Since(start))
			}
		}
	}
	logger.Debugf("PA Status after reconcile: %#v", pa.Status.Status)
}

func setActivationStart(pa *autoscalingv1alpha1.PodAutoscaler, start time.Time) {
	if pa.Status.Annotations == nil {
		pa.Status.Annotations = make(map[string]string, 1)
	}
	pa.Status.Annotations[activationStartStatusKey] = start.UTC().Format(time.RFC3339Nano)
}

func getActivationStart(pa *autoscalingv1alpha1.PodAutoscaler) (time.Time, bool) {
	raw, ok := pa.Status.Annotations[activationStartStatusKey]
	if !ok || raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func clearActivationStart(pa *autoscalingv1alpha1.PodAutoscaler) {
	delete(pa.Status.Annotations, activationStartStatusKey)
	if len(pa.Status.Annotations) == 0 {
		pa.Status.Annotations = nil
	}
}

func activationKey(pa *autoscalingv1alpha1.PodAutoscaler, start time.Time) string {
	return fmt.Sprintf("%s/%s:%s:%d", pa.Namespace, pa.Name, pa.UID, start.UTC().UnixNano())
}

func (c *Reconciler) hasConfirmedZeroScale(pa *autoscalingv1alpha1.PodAutoscaler, podCounter resourceutil.PodAccessor) bool {
	if c.scaler == nil || c.scaler.listerFactory == nil || c.podsLister == nil {
		return false
	}
	ps, err := resourceutil.GetScaleResource(pa.Namespace, pa.Spec.ScaleTargetRef, c.scaler.listerFactory)
	if err != nil || ps == nil || ps.Spec.Replicas == nil || *ps.Spec.Replicas != 0 {
		return false
	}
	ready, notReady, _, _, err := podCounter.PodCountsByState()
	return err == nil && ready == 0 && notReady == 0
}

func (c *Reconciler) getOrCreateMetrics(pa *autoscalingv1alpha1.PodAutoscaler) *kpaMetrics {
	key := types.NamespacedName{Name: pa.Name, Namespace: pa.Namespace}

	m, ok := cast[*kpaMetrics](c.metricsMap.Load(key))
	if !ok {
		serviceLabel := pa.Labels[serving.ServiceLabelKey] // This might be empty.
		configLabel := pa.Labels[serving.ConfigurationLabelKey]

		attrs := attribute.NewSet(
			metrics.K8sNamespaceKey.With(pa.Namespace),
			metrics.RevisionNameKey.With(pa.Name),
			metrics.ServiceNameKey.With(serviceLabel),
			metrics.ConfigurationNameKey.With(configLabel),
		)
		m = newMetrics(otel.GetMeterProvider(), attrs)
		c.metricsMap.Store(key, m)
	}
	return m
}

func (c *Reconciler) reportMetrics(pa *autoscalingv1alpha1.PodAutoscaler, pc podCounts) *kpaMetrics {
	m := c.getOrCreateMetrics(pa)
	m.Record(pc)
	return m
}

func cast[T any](x any, ok bool) (T, bool) {
	var val T
	if ok {
		return x.(T), true
	}
	return val, false
}

// computeActiveCondition updates the status of a PA given the current scale (got), desired scale (want)
// active threshold (min), and the current status, as per the following table:
//
//	| Want | Got    | min   | Status     | New status |
//	| 0    | <any>  | <any> | <any>      | inactive   |
//	| >0   | < min  | <any> | <any>      | activating |
//	| >0   | >= min | <any> | <any>      | active     |
//	| -1   | < min  | <any> | inactive   | inactive   |
//	| -1   | < min  | <any> | activating | activating |
//	| -1   | < min  | <any> | active     | activating |
//	| -1   | >= min | <any> | inactive   | inactive   |
//	| -1   | >= min | 0     | activating | inactive   |
//	| -1   | >= min | 0     | active     | inactive   | <-- this case technically is impossible.
//	| -1   | >= min | >0    | activating | active     |
//	| -1   | >= min | >0    | active     | active     |
func computeActiveCondition(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler, pc podCounts) {
	minReady := activeThreshold(ctx, pa)
	sksReady := pa.Status.GetCondition(autoscalingv1alpha1.PodAutoscalerConditionSKSReady).IsTrue()
	// Revision readiness relies on initialization, so wait for the public
	// endpoints as well as the pods before allowing traffic to a new revision.
	// Initial scale zero intentionally initializes without ready pods or SKS.
	if pc.ready >= minReady && pa.Status.ServiceName != "" && (minReady == 0 || sksReady) {
		pa.Status.MarkScaleTargetInitialized()
	}

	switch {
	// Need to check for minReady = 0 because in the initialScale 0 case, pc.want will be -1.
	case pc.want == 0 || minReady == 0:
		if pa.Status.IsActivating() && minReady > 0 {
			// We only ever scale to zero while activating if we fail to activate within the progress deadline.
			pa.Status.MarkInactive("TimedOut", "The target could not be activated.")
		} else {
			pa.Status.MarkInactive(noTrafficReason, "The target is not receiving traffic.")
		}

	case pc.ready < minReady:
		if pc.want > 0 || !pa.Status.IsInactive() {
			pa.Status.MarkActivating(
				"Queued", "Requests to the target are being buffered as resources are provisioned.")
		} else {
			// This is for the initialScale 0 case. In the first iteration, minReady is 0,
			// but for the following iterations, minReady is 1. pc.want will continue being
			// -1 until we start receiving metrics, so we will end up here.
			// Even though PA is already been marked as inactive in the first iteration, we
			// still need to set it again. Otherwise reconciliation will fail with NewObservedGenFailure
			// because we cannot go through one iteration of reconciliation without setting
			// some status.
			pa.Status.MarkInactive(noTrafficReason, "The target is not receiving traffic.")
		}

	case pc.ready >= minReady:
		if pc.want > 0 || !pa.Status.IsInactive() {
			pa.Status.MarkActive()
		}
	}
}

// activeThreshold returns the scale required for the pa to be marked Active
func activeThreshold(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) int {
	asConfig := config.FromContext(ctx).Autoscaler
	min, _ := pa.ScaleBounds(asConfig)
	if !pa.Status.IsScaleTargetInitialized() {
		initialScale := resources.GetInitialScale(asConfig, pa)
		return int(max(min, initialScale))
	}
	return int(max(min, 1))
}

// resolveScrapeTarget returns metric service name to be scraped based on TBC configuration
// TBC == -1 => activator in path, don't scrape the service
func resolveScrapeTarget(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) string {
	tbc := resolveTBC(ctx, pa)
	if tbc == -1 {
		return ""
	}

	return pa.Status.MetricsServiceName
}

func resolveTBC(ctx context.Context, pa *autoscalingv1alpha1.PodAutoscaler) float64 {
	if v, ok := pa.TargetBC(); ok {
		return v
	}

	return config.FromContext(ctx).Autoscaler.TargetBurstCapacity
}

func computeNumActivators(readyPods int, decider *scaling.Decider) int32 {
	if decider.Spec.TargetBurstCapacity == 0 {
		return int32(minActivators)
	}

	capacityToCover := float64(readyPods) * decider.Spec.TotalValue

	// Add the respective TargetBurstCapacity to calculate the amount of activators
	// needed to cover that.
	if decider.Spec.TargetBurstCapacity > 0 {
		capacityToCover += decider.Spec.TargetBurstCapacity
	}

	return int32(math.Max(minActivators, math.Ceil(capacityToCover/decider.Spec.ActivatorCapacity)))
}
