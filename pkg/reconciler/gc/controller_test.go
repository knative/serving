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

package gc

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clocktest "k8s.io/utils/clock/testing"

	"knative.dev/pkg/configmap"
	pkgrec "knative.dev/pkg/reconciler"
	"knative.dev/pkg/system"
	apiconfig "knative.dev/serving/pkg/apis/config"
	v1 "knative.dev/serving/pkg/apis/serving/v1"
	servingclient "knative.dev/serving/pkg/client/injection/client/fake"
	fakeconfigurationinformer "knative.dev/serving/pkg/client/injection/informers/serving/v1/configuration/fake"
	fakerevisioninformer "knative.dev/serving/pkg/client/injection/informers/serving/v1/revision/fake"
	"knative.dev/serving/pkg/gc"

	. "knative.dev/pkg/reconciler/testing"
	. "knative.dev/serving/pkg/testing/v1"
)

func gcConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: system.Namespace(),
			Name:      gc.ConfigName,
		},
		Data: data,
	}
}

// A config-gc change must re-run GC for existing Configurations, without
// waiting for them (or their Revisions) to change.
func TestGlobalResyncOnGCConfigChange(t *testing.T) {
	const ns, name = "foo", "keep-one"

	ctx, cancel, informers := SetupFakeContextWithCancel(t)
	watcher := &configmap.ManualWatcher{Namespace: system.Namespace()}
	ctrl := NewController(ctx, watcher)

	// Start with every deletion setting disabled, so the initial sync deletes nothing.
	watcher.OnChange(gcConfigMap(map[string]string{
		"retain-since-create-time":      "disabled",
		"retain-since-last-active-time": "disabled",
		"min-non-active-revisions":      "0",
		"max-non-active-revisions":      "disabled",
	}))
	watcher.OnChange(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: system.Namespace(),
			Name:      apiconfig.FeaturesConfigName,
		},
	})

	if la, ok := ctrl.Reconciler.(pkgrec.LeaderAware); ok {
		la.Promote(pkgrec.UniversalBucket(), func(pkgrec.Bucket, types.NamespacedName) {})
	}

	waitInformers, err := RunAndSyncInformers(ctx, informers...)
	if err != nil {
		t.Fatal("Failed to start informers:", err)
	}
	grp := errgroup.Group{}
	defer func() {
		cancel()
		if err := grp.Wait(); err != nil {
			t.Error("Wait() =", err)
		}
		waitInformers()
	}()
	if err := watcher.Start(ctx.Done()); err != nil {
		t.Fatal("Failed to start watcher:", err)
	}
	grp.Go(func() error { return ctrl.RunContext(ctx, 1) })

	fc := clocktest.NewFakePassiveClock(time.Now())
	now := time.Now()
	client := servingclient.Get(ctx).ServingV1()
	if _, err := client.Configurations(ns).Create(ctx, cfg(name, ns, 4,
		WithLatestCreated("4"), WithLatestReady("4"), WithConfigObservedGen),
		metav1.CreateOptions{}); err != nil {
		t.Fatal("Failed to create Configuration:", err)
	}
	for gen, state := range map[int64]v1.RoutingState{
		1: v1.RoutingStateReserve,
		2: v1.RoutingStateReserve,
		3: v1.RoutingStateReserve,
		4: v1.RoutingStateActive,
	} {
		r := rev(name, ns, gen, MarkRevisionReady,
			WithRevName(string(rune('0'+gen))),
			WithRoutingState(state, fc),
			WithRoutingStateModified(now.Add(time.Duration(gen-10)*time.Minute)))
		if _, err := client.Revisions(ns).Create(ctx, r, metav1.CreateOptions{}); err != nil {
			t.Fatal("Failed to create Revision:", err)
		}
	}

	// Let the initial sync of the Configuration finish under the disabled config.
	revL := fakerevisioninformer.Get(ctx).Lister().Revisions(ns)
	cfgL := fakeconfigurationinformer.Get(ctx).Lister().Configurations(ns)
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		revs, _ := revL.List(labels.Everything())
		_, cerr := cfgL.Get(name)
		return len(revs) == 4 && cerr == nil && ctrl.WorkQueue().Len() == 0, nil
	}); err != nil {
		t.Fatal("Informers never saw the objects:", err)
	}
	time.Sleep(500 * time.Millisecond)
	if revs, _ := client.Revisions(ns).List(ctx, metav1.ListOptions{}); len(revs.Items) != 4 {
		t.Fatalf("GC deleted revisions under the disabled config: got %d, want 4", len(revs.Items))
	}

	// Enable GC. Nothing else changes, so only the config-gc resync can trigger it.
	watcher.OnChange(gcConfigMap(map[string]string{
		"retain-since-create-time":      "disabled",
		"retain-since-last-active-time": "disabled",
		"min-non-active-revisions":      "0",
		"max-non-active-revisions":      "1",
	}))

	if err := wait.PollUntilContextTimeout(ctx, 25*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		revs, err := client.Revisions(ns).List(ctx, metav1.ListOptions{})
		return err == nil && len(revs.Items) == 2, nil
	}); err != nil {
		revs, _ := client.Revisions(ns).List(ctx, metav1.ListOptions{})
		t.Fatalf("Revisions were not collected after the config-gc change: got %d, want 2", len(revs.Items))
	}
}
