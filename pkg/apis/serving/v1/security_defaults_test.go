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

package v1

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/ptr"
	"knative.dev/serving/pkg/apis/config"
)

func templateWithImage(image string) RevisionTemplateSpec {
	return RevisionTemplateSpec{
		Spec: RevisionSpec{
			PodSpec: corev1.PodSpec{
				Containers: []corev1.Container{{Image: image}},
			},
		},
	}
}

func securityContextOf(rts RevisionTemplateSpec) *corev1.SecurityContext {
	return rts.Spec.PodSpec.Containers[0].SecurityContext
}

// update does what the webhook does for an update: it also sets defaults on the old object.
func update(ctx context.Context, old, updated apis.Defaultable) {
	old.SetDefaults(ctx)
	updated.SetDefaults(apis.WithinUpdate(ctx, old))
}

func contextWithSecurePodDefaults(flag config.Flag) context.Context {
	cfg := config.FromContextOrDefaults(context.Background())
	if flag != "" {
		cfg.Features.SecurePodDefaults = flag
		cfg.Features.SecurePodDefaultsUnset = false
	}
	return config.ToContext(context.Background(), cfg)
}

func TestSecurityDefaultsNewService(t *testing.T) {
	tests := []struct {
		flag config.Flag
		want *corev1.SecurityContext
	}{{
		flag: "",
		want: defaultSecurityContext,
	}, {
		flag: config.Disabled,
	}, {
		flag: config.AllowRootBounded,
		want: defaultSecurityContext,
	}}
	for _, test := range tests {
		t.Run("flag "+string(test.flag), func(t *testing.T) {
			ctx := contextWithSecurePodDefaults(test.flag)
			svc := &Service{}
			svc.Spec.Template = templateWithImage("one")
			svc.SetDefaults(apis.WithinCreate(ctx))
			if diff := cmp.Diff(test.want, securityContextOf(svc.Spec.Template)); diff != "" {
				t.Fatal("New Service (-want, +got) =", diff)
			}

			// Someone replaces the Service, and does not know about the defaults.
			replaced := svc.DeepCopy()
			replaced.Spec.Template = templateWithImage("two")
			update(ctx, svc, replaced)
			if diff := cmp.Diff(test.want, securityContextOf(replaced.Spec.Template)); diff != "" {
				t.Error("Updated Service (-want, +got) =", diff)
			}
		})
	}
}

func TestSecurityDefaultsKeepCapabilities(t *testing.T) {
	svc := &Service{}
	const spec = `{"spec": {"template": {"spec": {"containers": [{"image": "one", "securityContext": {"capabilities": {}}}]}}}}`
	if err := json.Unmarshal([]byte(spec), svc); err != nil {
		t.Fatal("Unmarshal() =", err)
	}
	svc.SetDefaults(apis.WithinCreate(context.Background()))

	want := defaultSecurityContext.DeepCopy()
	want.Capabilities = &corev1.Capabilities{}
	if diff := cmp.Diff(want, securityContextOf(svc.Spec.Template)); diff != "" {
		t.Error("New Service (-want, +got) =", diff)
	}
}

func TestSecurityDefaultsExistingService(t *testing.T) {
	// The Service was created with an older version.
	existing := &Service{ObjectMeta: metav1.ObjectMeta{Name: "existing", UID: "123"}}
	existing.Spec.Template = templateWithImage("one")
	existing.SetDefaults(apis.WithinCreate(contextWithSecurePodDefaults(config.Disabled)))

	tests := []struct {
		name   string
		flag   config.Flag
		change func(*Service)
		want   *corev1.SecurityContext
	}{{
		name:   "no change",
		change: func(*Service) {},
	}, {
		name:   "new image",
		change: func(s *Service) { s.Spec.Template = templateWithImage("two") },
	}, {
		name: "new image and explicit security context",
		change: func(s *Service) {
			s.Spec.Template = templateWithImage("two")
			s.Spec.Template.Spec.PodSpec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsNonRoot: ptr.Bool(true)}
		},
		want: &corev1.SecurityContext{RunAsNonRoot: ptr.Bool(true)},
	}, {
		name:   "explicit value for secure-pod-defaults",
		flag:   config.AllowRootBounded,
		change: func(*Service) {},
		want:   defaultSecurityContext,
	}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			updated := existing.DeepCopy()
			test.change(updated)
			update(contextWithSecurePodDefaults(test.flag), existing.DeepCopy(), updated)
			if diff := cmp.Diff(test.want, securityContextOf(updated.Spec.Template)); diff != "" {
				t.Error("Updated Service (-want, +got) =", diff)
			}
		})
	}

	// Controllers set defaults on the objects they read. There must be no difference to
	// the objects in the API server, and to the copies which belong to these objects.
	t.Run("controllers", func(t *testing.T) {
		ctx := contextWithSecurePodDefaults("")
		svc := existing.DeepCopy()
		svc.SetDefaults(ctx)
		if diff := cmp.Diff(existing, svc, ignoreUnexportedResources); diff != "" {
			t.Error("Service (-want, +got) =", diff)
		}

		cfg := &Configuration{ObjectMeta: metav1.ObjectMeta{Name: "existing", UID: "456", OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(svc)}}}
		cfg.Spec.Template = *svc.Spec.Template.DeepCopy()
		cfg.SetDefaults(apis.WithinCreate(ctx))
		if diff := cmp.Diff(svc.Spec.Template, cfg.Spec.Template, ignoreUnexportedResources); diff != "" {
			t.Error("Configuration (-want, +got) =", diff)
		}

		rev := &Revision{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{*kmeta.NewControllerRef(cfg)}}}
		rev.Spec = *cfg.Spec.Template.Spec.DeepCopy()
		rev.SetDefaults(apis.WithinCreate(ctx))
		if diff := cmp.Diff(cfg.Spec.Template.Spec, rev.Spec, ignoreUnexportedResources); diff != "" {
			t.Error("Revision (-want, +got) =", diff)
		}
	})
}
