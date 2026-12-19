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

package statforwarder

import (
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/hash"
	logtesting "knative.dev/pkg/logging/testing"
)

// TestLeaseFilterHandlesDeleteTombstones verifies that the lease event filter
// does not panic when an informer delivers a DeletedFinalStateUnknown
// tombstone (e.g. after a watch relist following an API server disconnect).
func TestLeaseFilterHandlesDeleteTombstones(t *testing.T) {
	const ns = "knative-serving"
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: bucket1},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To("pod-a_" + testIP1)},
	}

	for _, tc := range []struct {
		name string
		obj  interface{}
		want bool
	}{{
		name: "lease",
		obj:  lease,
		want: true,
	}, {
		name: "tombstone wrapping a lease",
		obj:  cache.DeletedFinalStateUnknown{Key: ns + "/" + bucket1, Obj: lease},
		want: true,
	}, {
		name: "tombstone wrapping a non-lease",
		obj:  cache.DeletedFinalStateUnknown{Key: "k", Obj: "not a lease"},
		want: false,
	}, {
		name: "tombstone wrapping nil",
		obj:  cache.DeletedFinalStateUnknown{Key: "k"},
		want: false,
	}, {
		name: "non-lease object",
		obj:  &metav1.PartialObjectMetadata{},
		want: false,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			lt := &leaseTracker{
				logger: logtesting.TestLogger(t),
				bs:     hash.NewBucketSet(sets.New(bucket1)),
				id2ip:  map[string]string{},
				fwd:    &Forwarder{processors: map[string]bucketProcessor{}},
			}
			if got := lt.filterFunc(ns)(tc.obj); got != tc.want {
				t.Errorf("filterFunc() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLeaseHandlerOnDeleteTombstone drives the real client-go handler wrapper
// with a tombstone, as the shared informer does on delete after a relist.
func TestLeaseHandlerOnDeleteTombstone(t *testing.T) {
	const ns = "knative-serving"
	lt := &leaseTracker{
		logger: logtesting.TestLogger(t),
		bs:     hash.NewBucketSet(sets.New(bucket1)),
		id2ip:  map[string]string{},
		fwd:    &Forwarder{processors: map[string]bucketProcessor{}},
	}
	h := cache.FilteringResourceEventHandler{
		FilterFunc: lt.filterFunc(ns),
		Handler:    cache.ResourceEventHandlerFuncs{},
	}
	// Must not panic.
	h.OnDelete(cache.DeletedFinalStateUnknown{Key: ns + "/" + bucket1, Obj: &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: bucket1},
	}})
}
