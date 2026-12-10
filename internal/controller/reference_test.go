/*
Copyright 2026 The Crossplane Authors.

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

package controller

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
)

func TestIsIdentityOnly(t *testing.T) {
	type args struct {
		raw string
	}
	type want struct {
		identityOnly bool
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"ClusterScoped": {
			reason: "A cluster-scoped resource identity has no desired fields.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live"}}`},
			want:   want{identityOnly: true},
		},
		"Namespaced": {
			reason: "A namespace is part of the resource identity.",
			args:   args{raw: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"live","namespace":"default"}}`},
			want:   want{identityOnly: true},
		},
		"Data": {
			reason: "Data expresses desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"live"},"data":{"key":"value"}}`},
			want:   want{identityOnly: false},
		},
		"EmptyData": {
			reason: "Empty data still expresses desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"live"},"data":{}}`},
			want:   want{identityOnly: false},
		},
		"Labels": {
			reason: "Labels express desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live","labels":{"app":"desired"}}}`},
			want:   want{identityOnly: false},
		},
		"EmptyLabels": {
			reason: "Empty labels still express desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live","labels":{}}}`},
			want:   want{identityOnly: false},
		},
		"Annotations": {
			reason: "Annotations express desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live","annotations":{"key":"value"}}}`},
			want:   want{identityOnly: false},
		},
		"Finalizers": {
			reason: "Finalizers express desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live","finalizers":["keep"]}}`},
			want:   want{identityOnly: false},
		},
		"EmptySpec": {
			reason: "An empty spec still expresses desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live"},"spec":{}}`},
			want:   want{identityOnly: false},
		},
		"NullSpec": {
			reason: "A null spec still expresses desired state.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live"},"spec":null}`},
			want:   want{identityOnly: false},
		},
		"Status": {
			reason: "Status is outside the resource identity.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"live"},"status":{}}`},
			want:   want{identityOnly: false},
		},
		"MissingMetadata": {
			reason: "A manifest without metadata is not an identity-only reference.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace"}`},
			want:   want{identityOnly: false},
		},
		"NullMetadata": {
			reason: "Null metadata is not a resource identity.",
			args:   args{raw: `{"apiVersion":"v1","kind":"Namespace","metadata":null}`},
			want:   want{identityOnly: false},
		},
		"NilManifest": {
			reason: "A nil manifest is not an identity-only reference.",
			want:   want{identityOnly: false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var manifest *unstructured.Unstructured
			if tc.args.raw != "" {
				manifest = &unstructured.Unstructured{}
				if err := json.Unmarshal([]byte(tc.args.raw), manifest); err != nil {
					t.Fatal(err)
				}
			}
			before := manifest.DeepCopy()
			got := IsIdentityOnly(manifest)
			if diff := cmp.Diff(tc.want.identityOnly, got); diff != "" {
				t.Errorf("%s\nIsIdentityOnly(...): -want identityOnly, +got identityOnly:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(before, manifest); diff != "" {
				t.Errorf("%s\nIsIdentityOnly(...): -want manifest, +got manifest:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestIsObserveOnly(t *testing.T) {
	type args struct {
		policies xpv2.ManagementPolicies
	}
	type want struct {
		observeOnly bool
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NilPolicies": {
			reason: "Nil policies allow neither creation nor updates.",
			args:   args{policies: nil},
			want:   want{observeOnly: true},
		},
		"EmptyPolicies": {
			reason: "Empty policies allow neither creation nor updates.",
			args:   args{policies: xpv2.ManagementPolicies{}},
			want:   want{observeOnly: true},
		},
		"Observe": {
			reason: "Observe alone allows neither creation nor updates.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve}},
			want:   want{observeOnly: true},
		},
		"ObserveDelete": {
			reason: "Delete does not allow creation or updates.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionDelete}},
			want:   want{observeOnly: true},
		},
		"Delete": {
			reason: "Delete alone does not allow creation or updates.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionDelete}},
			want:   want{observeOnly: true},
		},
		"Create": {
			reason: "Create allows resource creation.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate}},
			want:   want{observeOnly: false},
		},
		"Update": {
			reason: "Update allows resource updates.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate}},
			want:   want{observeOnly: false},
		},
		"All": {
			reason: "All allows creation and updates.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionAll}},
			want:   want{observeOnly: false},
		},
		"ObserveAll": {
			reason: "All allows creation and updates even alongside Observe.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionAll}},
			want:   want{observeOnly: false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := IsObserveOnly(tc.args.policies)
			if diff := cmp.Diff(tc.want.observeOnly, got); diff != "" {
				t.Errorf("%s\nIsObserveOnly(...): -want observeOnly, +got observeOnly:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestCanCreate(t *testing.T) {
	type args struct {
		policies xpv2.ManagementPolicies
	}
	type want struct {
		canCreate bool
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NilPolicies": {
			reason: "Nil policies don't allow creation.",
			args:   args{policies: nil},
			want:   want{canCreate: false},
		},
		"Observe": {
			reason: "Observe alone doesn't allow creation.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve}},
			want:   want{canCreate: false},
		},
		"ObserveUpdate": {
			reason: "Update doesn't allow creation.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate}},
			want:   want{canCreate: false},
		},
		"ObserveCreate": {
			reason: "Create allows creation.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate}},
			want:   want{canCreate: true},
		},
		"All": {
			reason: "All allows creation.",
			args:   args{policies: xpv2.ManagementPolicies{xpv2.ManagementActionAll}},
			want:   want{canCreate: true},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := CanCreate(tc.args.policies)
			if diff := cmp.Diff(tc.want.canCreate, got); diff != "" {
				t.Errorf("%s\nCanCreate(...): -want canCreate, +got canCreate:\n%s", tc.reason, diff)
			}
		})
	}
}
