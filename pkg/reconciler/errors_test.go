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

package reconciler

import (
	"errors"
	"fmt"
	"testing"

	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func TestIsTerminalAPIError(t *testing.T) {
	gr := schema.GroupResource{Group: "apps", Resource: "deployments"}
	gk := schema.GroupKind{Group: "apps", Kind: "Deployment"}

	tests := []struct {
		name string
		err  error
		want bool
	}{{
		name: "nil",
	}, {
		name: "plain error",
		err:  errors.New("boom"),
	}, {
		name: "invalid",
		err:  apierrs.NewInvalid(gk, "foo", field.ErrorList{field.Required(field.NewPath("spec"), "")}),
		want: true,
	}, {
		name: "forbidden",
		err:  apierrs.NewForbidden(gr, "foo", errors.New("admission webhook denied the request")),
		want: true,
	}, {
		name: "bad request",
		err:  apierrs.NewBadRequest("bad"),
		want: true,
	}, {
		name: "wrapped forbidden",
		err:  fmt.Errorf("failed to create: %w", apierrs.NewForbidden(gr, "foo", errors.New("exceeded quota"))),
		want: true,
	}, {
		name: "conflict",
		err:  apierrs.NewConflict(gr, "foo", errors.New("conflict")),
	}, {
		name: "already exists",
		err:  apierrs.NewAlreadyExists(gr, "foo"),
	}, {
		name: "server timeout",
		err:  apierrs.NewServerTimeout(gr, "create", 1),
	}, {
		name: "internal error",
		err:  apierrs.NewInternalError(errors.New("etcd unavailable")),
	}, {
		name: "too many requests",
		err:  apierrs.NewTooManyRequests("slow down", 1),
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTerminalAPIError(tc.err); got != tc.want {
				t.Errorf("IsTerminalAPIError() = %v, want %v", got, tc.want)
			}
		})
	}
}
