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

package resources

import (
	"math"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/ptr"

	"knative.dev/serving/pkg/apis/autoscaling"
	autoscalingv1alpha1 "knative.dev/serving/pkg/apis/autoscaling/v1alpha1"
	"knative.dev/serving/pkg/autoscaler/config/autoscalerconfig"
)

// MakeHPA creates an HPA resource from a PA resource.
func MakeHPA(pa *autoscalingv1alpha1.PodAutoscaler, config *autoscalerconfig.Config) *autoscalingv2.HorizontalPodAutoscaler {
	minScale, maxScale := pa.ScaleBounds(config)
	if maxScale == 0 {
		maxScale = math.MaxInt32 // default to no limit
	}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pa.Name,
			Namespace:       pa.Namespace,
			Labels:          pa.Labels,
			Annotations:     pa.Annotations,
			OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(pa)},
		},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: pa.Spec.ScaleTargetRef.APIVersion,
				Kind:       pa.Spec.ScaleTargetRef.Kind,
				Name:       pa.Spec.ScaleTargetRef.Name,
			},
		},
	}
	hpa.Spec.MaxReplicas = maxScale
	if minScale > 0 {
		hpa.Spec.MinReplicas = &minScale
	}

	if target, ok := pa.Target(); ok {
		switch pa.Metric() {
		case autoscaling.CPU:
			hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{
					Name: corev1.ResourceCPU,
					Target: autoscalingv2.MetricTarget{
						Type:               autoscalingv2.UtilizationMetricType,
						AverageUtilization: ptr.Int32(int32(math.Ceil(target))),
					},
				},
			}}

		case autoscaling.Memory:
			memory := resource.NewQuantity(int64(target)*1024*1024, resource.BinarySI)
			hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{
					Name: corev1.ResourceMemory,
					Target: autoscalingv2.MetricTarget{
						Type:         autoscalingv2.AverageValueMetricType,
						AverageValue: memory,
					},
				},
			}}
		default:
			targetQuantity := resource.NewQuantity(int64(target), resource.DecimalSI)
			hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
				Type: autoscalingv2.PodsMetricSourceType,
				Pods: &autoscalingv2.PodsMetricSource{
					Metric: autoscalingv2.MetricIdentifier{
						Name: pa.Metric(),
					},
					Target: autoscalingv2.MetricTarget{
						Type:         autoscalingv2.AverageValueMetricType,
						AverageValue: targetQuantity,
					},
				},
			}}
		}
	}

	var scaleUpRules, scaleDownRules *autoscalingv2.HPAScalingRules
	if window, hasWindow := pa.Window(); hasWindow {
		windowSeconds := int32(window.Seconds())
		scaleUpRules = &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: &windowSeconds,
		}
		scaleDownRules = &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: &windowSeconds,
		}
	}

	if delay, hasDelay := pa.ScaleDownDelay(); hasDelay {
		delaySeconds := int32(min(delay, autoscaling.WindowMax).Seconds())
		scaleDownRules = &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: &delaySeconds,
		}
	} else if config.ScaleDownDelay > 0 {
		// Kubernetes HPA caps stabilizationWindowSeconds at 3600s (WindowMax).
		delaySeconds := int32(min(config.ScaleDownDelay, autoscaling.WindowMax).Seconds())
		scaleDownRules = &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: &delaySeconds,
		}
	}

	if scaleUpRules != nil || scaleDownRules != nil {
		hpa.Spec.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{
			ScaleDown: scaleDownRules,
			ScaleUp:   scaleUpRules,
		}
	}

	return hpa
}
