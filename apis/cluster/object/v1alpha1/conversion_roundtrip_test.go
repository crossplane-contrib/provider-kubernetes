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

package v1alpha1_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/randfill"
	"sigs.k8s.io/yaml"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	"github.com/crossplane-contrib/provider-kubernetes/apis/cluster/object/v1alpha1"
	"github.com/crossplane-contrib/provider-kubernetes/apis/cluster/object/v1alpha2"
)

const objectCRD = "../../../../package/crds/kubernetes.crossplane.io_objects.yaml"

const roundTrips = 200

// The API server applies a version's schema defaults when it decodes a
// request in that version and when it reads the storage version (v1alpha2)
// from etcd, but not to the result of a conversion. These tests send
// fuzzed Objects through the conversion the way the API server does, as JSON
// and with those defaults applied, and require the result to be unchanged.
// A difference means a write through v1alpha1 changes the stored Object,
// which either loses data or, for a defaulted field, makes every no-op write
// bump its resourceVersion.

func TestConvertHubSpokeHubRoundTrip(t *testing.T) {
	schemas := objectSchemas(t)
	cases := map[string]struct {
		nilChance float64
	}{
		"NoNilFields":   {nilChance: 0},
		"SomeNilFields": {nilChance: 0.3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := filler(tc.nilChance)
			for i := range roundTrips {
				hub := &v1alpha2.Object{}
				f.Fill(hub)
				hub.TypeMeta = metav1.TypeMeta{}

				// The stored Object as the API server reads it.
				stored := defaulted(t, hub, schemas["v1alpha2"])
				read := &v1alpha2.Object{}
				decode(t, stored, read)

				view := &v1alpha1.Object{}
				if err := view.ConvertFrom(read); err != nil {
					t.Fatalf("round trip %d: ConvertFrom(...): %v", i, err)
				}

				// A v1alpha1 client writes back what it read.
				spoke := &v1alpha1.Object{}
				decode(t, defaulted(t, view, schemas["v1alpha1"]), spoke)

				back := &v1alpha2.Object{}
				if err := spoke.ConvertTo(back); err != nil {
					t.Fatalf("round trip %d: ConvertTo(...): %v", i, err)
				}

				if diff := cmp.Diff(stored, asMap(t, back)); diff != "" {
					t.Fatalf("round trip %d: v1alpha2 -> v1alpha1 -> v1alpha2: -want stored, +got:\n%s", i, diff)
				}
			}
		})
	}
}

func TestConvertSpokeHubSpokeRoundTrip(t *testing.T) {
	schemas := objectSchemas(t)
	cases := map[string]struct {
		nilChance float64
	}{
		"NoNilFields":   {nilChance: 0},
		"SomeNilFields": {nilChance: 0.3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := filler(tc.nilChance)
			for i := range roundTrips {
				spoke := &v1alpha1.Object{}
				f.Fill(spoke)
				spoke.TypeMeta = metav1.TypeMeta{}
				// The deprecated providerRef has no v1alpha2 field and is
				// dropped by design.
				spoke.Spec.ProviderReference = nil

				// The Object as a v1alpha1 client writes it.
				written := defaulted(t, spoke, schemas["v1alpha1"])
				in := &v1alpha1.Object{}
				decode(t, written, in)

				hub := &v1alpha2.Object{}
				if err := in.ConvertTo(hub); err != nil {
					t.Fatalf("round trip %d: ConvertTo(...): %v", i, err)
				}

				stored := asMap(t, hub)
				if diff := cmp.Diff(defaulted(t, hub, schemas["v1alpha2"]), stored); diff != "" {
					t.Fatalf("round trip %d: ConvertTo(...) output lacks v1alpha2 defaults: -want defaulted, +got:\n%s", i, diff)
				}
				read := &v1alpha2.Object{}
				decode(t, stored, read)

				view := &v1alpha1.Object{}
				if err := view.ConvertFrom(read); err != nil {
					t.Fatalf("round trip %d: ConvertFrom(...): %v", i, err)
				}

				if diff := cmp.Diff(written, asMap(t, view)); diff != "" {
					t.Fatalf("round trip %d: v1alpha1 -> v1alpha2 -> v1alpha1: -want written, +got:\n%s", i, diff)
				}
			}
		})
	}
}

func TestConvertToManagementPolicyChange(t *testing.T) {
	type args struct {
		stored xpv2.ManagementPolicies
		policy *v1alpha1.ManagementPolicy
	}
	type want struct {
		view     v1alpha1.ManagementPolicy
		policies xpv2.ManagementPolicies
	}
	observe := v1alpha1.Observe
	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"UnrepresentableKept": {
			reason: "Policies v1alpha1 can't express should survive a write that leaves managementPolicy alone.",
			args: args{
				stored: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate},
			},
			want: want{
				view:     v1alpha1.Default,
				policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate},
			},
		},
		"ChangeThroughV1alpha1Wins": {
			reason: "A managementPolicy changed through v1alpha1 should replace the stashed policies.",
			args: args{
				stored: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate},
				policy: &observe,
			},
			want: want{
				view:     v1alpha1.Default,
				policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve},
			},
		},
		"RepresentableNotStashed": {
			reason: "Policies v1alpha1 can express should convert without the annotation.",
			args: args{
				stored: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionDelete},
			},
			want: want{
				view:     v1alpha1.ObserveDelete,
				policies: xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionDelete},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			hub := &v1alpha2.Object{
				ObjectMeta: metav1.ObjectMeta{Name: "o", CreationTimestamp: metav1.Unix(1, 0)},
				Spec: v1alpha2.ObjectSpec{
					ForProvider: v1alpha2.ObjectParameters{DeletionPropagationPolicy: metav1.DeletePropagationBackground},
				},
			}
			hub.SetManagementPolicies(tc.args.stored)

			view := &v1alpha1.Object{}
			if err := view.ConvertFrom(hub); err != nil {
				t.Fatalf("\n%s\nConvertFrom(...): %v", tc.reason, err)
			}
			if diff := cmp.Diff(tc.want.view, view.Spec.ManagementPolicy); diff != "" {
				t.Errorf("\n%s\nConvertFrom(...): -want managementPolicy, +got:\n%s", tc.reason, diff)
			}
			if tc.args.policy != nil {
				view.Spec.ManagementPolicy = *tc.args.policy
			}

			back := &v1alpha2.Object{}
			if err := view.ConvertTo(back); err != nil {
				t.Fatalf("\n%s\nConvertTo(...): %v", tc.reason, err)
			}
			if diff := cmp.Diff(tc.want.policies, back.GetManagementPolicies()); diff != "" {
				t.Errorf("\n%s\nConvertTo(...): -want managementPolicies, +got:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(map[string]string{}, back.GetAnnotations(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("\n%s\nConvertTo(...): -want annotations, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// filler fills Objects with random values that survive a JSON round trip.
func filler(nilChance float64) *randfill.Filler {
	return randfill.New().NilChance(nilChance).NumElements(0, 3).Funcs(
		func(r *runtime.RawExtension, c randfill.Continue) {
			r.Raw = fmt.Appendf(nil, `{"k%d":"v%d"}`, c.Intn(1000), c.Intn(1000))
		},
		func(t *metav1.Time, c randfill.Continue) {
			*t = metav1.Unix(c.Int63n(1<<32), 0)
		},
		func(m *metav1.ObjectMeta, c randfill.Continue) {
			c.FillNoCustom(m)
			m.ManagedFields = nil
		},
		func(p *v1alpha1.ManagementPolicy, c randfill.Continue) {
			// ConvertTo rejects values outside the v1alpha1 schema's enum.
			policies := []v1alpha1.ManagementPolicy{v1alpha1.Default, v1alpha1.ObserveCreateUpdate, v1alpha1.ObserveDelete, v1alpha1.Observe}
			*p = policies[c.Intn(len(policies))]
		},
	)
}

// objectSchemas returns the structural schema of each version of the Object
// CRD, keyed by version name.
func objectSchemas(t *testing.T) map[string]*structuralschema.Structural {
	t.Helper()
	b, err := os.ReadFile(objectCRD)
	if err != nil {
		t.Fatalf("cannot read the Object CRD: %v", err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(b, crd); err != nil {
		t.Fatalf("cannot parse the Object CRD: %v", err)
	}
	schemas := map[string]*structuralschema.Structural{}
	for _, v := range crd.Spec.Versions {
		props := &apiextensions.JSONSchemaProps{}
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, props, nil); err != nil {
			t.Fatalf("cannot convert the %s schema: %v", v.Name, err)
		}
		s, err := structuralschema.NewStructural(props)
		if err != nil {
			t.Fatalf("cannot build the %s structural schema: %v", v.Name, err)
		}
		schemas[v.Name] = s
	}
	return schemas
}

// defaulted returns obj as JSON with the defaults of schema s applied.
func defaulted(t *testing.T, obj any, s *structuralschema.Structural) map[string]any {
	t.Helper()
	u := asMap(t, obj)
	structuraldefaulting.Default(u, s)
	return u
}

// asMap returns obj as JSON, keeping numbers exact.
func asMap(t *testing.T, obj any) map[string]any {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("cannot marshal %T: %v", obj, err)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	u := map[string]any{}
	if err := d.Decode(&u); err != nil {
		t.Fatalf("cannot unmarshal %T: %v", obj, err)
	}
	return u
}

// decode decodes the JSON object u into obj.
func decode(t *testing.T, u map[string]any, obj any) {
	t.Helper()
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatalf("cannot marshal JSON object: %v", err)
	}
	if err := json.Unmarshal(b, obj); err != nil {
		t.Fatalf("cannot unmarshal into %T: %v", obj, err)
	}
}
