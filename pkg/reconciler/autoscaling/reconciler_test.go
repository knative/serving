/*
Copyright 2026 The Knative Authors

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

package autoscaling

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	nv1alpha1 "knative.dev/networking/pkg/apis/networking/v1alpha1"
	autoscalingv1alpha1 "knative.dev/serving/pkg/apis/autoscaling/v1alpha1"
)

func TestMarkSKSNotReady(t *testing.T) {
	failedSKS := func(generation, observedGeneration int64) *nv1alpha1.ServerlessService {
		sks := &nv1alpha1.ServerlessService{}
		sks.Generation = generation
		sks.Status.ObservedGeneration = observedGeneration
		sks.Status.InitializeConditions()
		sks.Status.MarkEndpointsNotOwned("Service", "foo")
		return sks
	}
	notReadySKS := &nv1alpha1.ServerlessService{}
	notReadySKS.Status.InitializeConditions()
	notReadySKS.Status.MarkEndpointsNotReady("NoHealthyBackends")

	tests := []struct {
		name        string
		sks         *nv1alpha1.ServerlessService
		wantStatus  corev1.ConditionStatus
		wantReason  string
		wantMessage string
	}{{
		name:        "no sks",
		wantStatus:  corev1.ConditionUnknown,
		wantReason:  "NotReady",
		wantMessage: "not ready",
	}, {
		name:        "sks not ready",
		sks:         notReadySKS,
		wantStatus:  corev1.ConditionUnknown,
		wantReason:  "NotReady",
		wantMessage: "not ready",
	}, {
		name:        "sks failed for an older generation",
		sks:         failedSKS(2, 1),
		wantStatus:  corev1.ConditionUnknown,
		wantReason:  "NotReady",
		wantMessage: "not ready",
	}, {
		name:        "sks failed",
		sks:         failedSKS(1, 1),
		wantStatus:  corev1.ConditionFalse,
		wantReason:  "NotOwned",
		wantMessage: "Resource foo of type Service is not owned by SKS",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pa := &autoscalingv1alpha1.PodAutoscaler{}
			pa.Status.InitializeConditions()

			MarkSKSNotReady(pa, tc.sks, "not ready")

			cond := pa.Status.GetCondition(autoscalingv1alpha1.PodAutoscalerConditionSKSReady)
			if cond.Status != tc.wantStatus || cond.Reason != tc.wantReason || cond.Message != tc.wantMessage {
				t.Errorf("SKSReady = %s %s: %s, want %s %s: %s",
					cond.Status, cond.Reason, cond.Message, tc.wantStatus, tc.wantReason, tc.wantMessage)
			}
		})
	}
}
