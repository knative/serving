/*
Copyright 2025 The Knative Authors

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

package revision

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/serving/pkg/apis/autoscaling"
	apiconfig "knative.dev/serving/pkg/apis/config"
	v1 "knative.dev/serving/pkg/apis/serving/v1"
	"knative.dev/serving/pkg/autoscaler/config/autoscalerconfig"
	servingfake "knative.dev/serving/pkg/client/clientset/versioned/fake"
	"knative.dev/serving/pkg/reconciler/revision/config"
)

func TestMergeMetadata(t *testing.T) {
	tests := []struct {
		name    string
		desired map[string]string
		current map[string]string
		want    map[string]string
	}{
		{
			name:    "preserve external annotations",
			desired: map[string]string{"serving.knative.dev/creator": "kubernetes-admin"},
			current: map[string]string{"kubectl.kubernetes.io/restartedAt": "2025-11-27T12:14:41+01:00"},
			want:    map[string]string{"serving.knative.dev/creator": "kubernetes-admin", "kubectl.kubernetes.io/restartedAt": "2025-11-27T12:14:41+01:00"},
		},
		{
			name:    "knative annotations from desired win",
			desired: map[string]string{"serving.knative.dev/lastModifier": "kubernetes-admin"},
			current: map[string]string{"serving.knative.dev/lastModifier": "old-user"},
			want:    map[string]string{"serving.knative.dev/lastModifier": "kubernetes-admin"},
		},
		{
			name:    "delete knative annotations not in desired",
			desired: map[string]string{"serving.knative.dev/creator": "kubernetes-admin"},
			current: map[string]string{"serving.knative.dev/creator": "kubernetes-admin", "autoscaling.knative.dev/min-scale": "2"},
			want:    map[string]string{"serving.knative.dev/creator": "kubernetes-admin"},
		},
		{
			name:    "app label from desired wins",
			desired: map[string]string{"app": "new-revision"},
			current: map[string]string{"app": "old-revision"},
			want:    map[string]string{"app": "new-revision"},
		},
		{
			name:    "mixed knative and external metadata",
			desired: map[string]string{"autoscaling.knative.dev/min-scale": "1", "app": "my-revision"},
			current: map[string]string{"autoscaling.knative.dev/target-burst-capacity": "0", "deployment.kubernetes.io/revision": "2", "kubectl.kubernetes.io/restartedAt": "2025-11-27T12:14:41+01:00"},
			want:    map[string]string{"autoscaling.knative.dev/min-scale": "1", "app": "my-revision", "deployment.kubernetes.io/revision": "2", "kubectl.kubernetes.io/restartedAt": "2025-11-27T12:14:41+01:00"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeMetadata(tt.desired, tt.current)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("mergeMetadata() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCreatePADefaultsFromAutoscalerConfig(t *testing.T) {
	ctx := config.ToContext(context.Background(), &config.Config{
		Config: &apiconfig.Config{
			Autoscaler: &autoscalerconfig.Config{
				PodAutoscalerClass:  autoscaling.KPA,
				PodAutoscalerMetric: autoscaling.RPS,
			},
		},
	})
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "rev-deploy", Namespace: "default"}}

	t.Run("applies configured metric for matching class", func(t *testing.T) {
		r := &Reconciler{client: servingfake.NewSimpleClientset()}
		rev := &v1.Revision{ObjectMeta: metav1.ObjectMeta{Name: "rev-kpa", Namespace: "default"}}
		pa, err := r.createPA(ctx, rev, deploy)
		if err != nil {
			t.Fatalf("createPA() error = %v", err)
		}
		if got, want := pa.Annotations[autoscaling.MetricAnnotationKey], autoscaling.RPS; got != want {
			t.Errorf("metric annotation = %q, want %q", got, want)
		}
	})

	t.Run("does not apply global kpa metric when revision overrides class to hpa", func(t *testing.T) {
		r := &Reconciler{client: servingfake.NewSimpleClientset()}
		rev := &v1.Revision{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rev-hpa",
				Namespace: "default",
				Annotations: map[string]string{
					autoscaling.ClassAnnotationKey: autoscaling.HPA,
				},
			},
		}
		pa, err := r.createPA(ctx, rev, deploy)
		if err != nil {
			t.Fatalf("createPA() error = %v", err)
		}
		if got := pa.Annotations[autoscaling.MetricAnnotationKey]; got != "" {
			t.Errorf("metric annotation = %q, want empty so HPA SetDefaults applies cpu", got)
		}
	})
}
