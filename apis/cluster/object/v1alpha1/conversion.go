/*
Copyright 2023 The Crossplane Authors.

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

package v1alpha1

import (
	"encoding/json"
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	"github.com/crossplane-contrib/provider-kubernetes/apis/cluster/object/v1alpha2"
)

// ConversionDataAnnotationKey stashes the v1alpha2 fields that v1alpha1 can't
// represent, so that a write through the deprecated v1alpha1 API keeps them
// instead of resetting them. ConvertFrom sets it only when the v1alpha1 view
// would lose a value. ConvertTo restores the fields and removes it, so it's
// never stored.
const ConversionDataAnnotationKey = "kubernetes.crossplane.io/object-conversion-data"

// conversionData holds the v1alpha2 Object fields that v1alpha1 has no way to
// represent, or represents lossily.
type conversionData struct {
	DeletionPropagationPolicy metav1.DeletionPropagation `json:"deletionPropagationPolicy,omitempty"`
	CelQuery                  string                     `json:"celQuery,omitempty"`
	// ManagementPolicies are restored only while the v1alpha1
	// managementPolicy is still ManagementPolicy, the value ConvertFrom
	// derived from them, so that a change made through v1alpha1 wins.
	ManagementPolicies *xpv2.ManagementPolicies `json:"managementPolicies,omitempty"`
	ManagementPolicy   ManagementPolicy         `json:"managementPolicy,omitempty"`
}

func (cd conversionData) empty() bool {
	return cd.DeletionPropagationPolicy == "" && cd.CelQuery == "" && cd.ManagementPolicies == nil
}

// ConvertTo converts this Object to the Hub version (v1alpha2).
func (src *Object) ConvertTo(dstRaw conversion.Hub) error {
	dst := dstRaw.(*v1alpha2.Object)

	// copy identical fields
	dst.ObjectMeta = src.ObjectMeta

	dst.Status = v1alpha2.ObjectStatus{
		ManagedResourceStatus: src.Status.ManagedResourceStatus,
		AtProvider: v1alpha2.ObjectObservation{
			Manifest: src.Status.AtProvider.Manifest,
		},
	}

	connectionDetails := make([]v1alpha2.ConnectionDetail, 0, len(src.Spec.ConnectionDetails))
	for _, cd := range src.Spec.ConnectionDetails {
		connectionDetails = append(connectionDetails, v1alpha2.ConnectionDetail{
			ObjectReference:       cd.ObjectReference,
			ToConnectionSecretKey: cd.ToConnectionSecretKey,
		})
	}

	references := make([]v1alpha2.Reference, 0, len(src.Spec.References))
	for _, r := range src.Spec.References {
		ref := v1alpha2.Reference{}
		if r.DependsOn != nil {
			ref.DependsOn = &v1alpha2.DependsOn{
				APIVersion: r.DependsOn.APIVersion,
				Kind:       r.DependsOn.Kind,
				Name:       r.DependsOn.Name,
				Namespace:  r.DependsOn.Namespace,
			}
		}
		if r.PatchesFrom != nil {
			ref.PatchesFrom = &v1alpha2.PatchesFrom{
				DependsOn: v1alpha2.DependsOn{
					APIVersion: r.PatchesFrom.APIVersion,
					Kind:       r.PatchesFrom.Kind,
					Name:       r.PatchesFrom.Name,
					Namespace:  r.PatchesFrom.Namespace,
				},
				FieldPath: r.PatchesFrom.FieldPath,
			}
		}
		ref.ToFieldPath = r.ToFieldPath
		references = append(references, ref)
	}

	dst.Spec = v1alpha2.ObjectSpec{
		ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
			WriteConnectionSecretToReference: src.GetWriteConnectionSecretToReference(),
			ProviderConfigReference:          src.GetProviderConfigReference(),
			DeletionPolicy:                   src.GetDeletionPolicy(),
		},
		ConnectionDetails: connectionDetails,
		ForProvider: v1alpha2.ObjectParameters{
			Manifest: src.Spec.ForProvider.Manifest,
		},
		References: references,
		Readiness: v1alpha2.Readiness{
			Policy: v1alpha2.ReadinessPolicy(src.Spec.Readiness.Policy),
		},
		Watch: src.Spec.Watch,
	}

	policies, err := managementPoliciesFrom(src.Spec.ManagementPolicy)
	if err != nil {
		return err
	}
	dst.Spec.ManagementPolicies = policies

	if err := restoreConversionData(src, dst); err != nil {
		return err
	}
	// The API server applies the v1alpha2 default when it reads the object,
	// not when it stores the result of a conversion. Setting it here keeps the
	// stored object the same whichever version it was written through.
	if dst.Spec.ForProvider.DeletionPropagationPolicy == "" {
		dst.Spec.ForProvider.DeletionPropagationPolicy = metav1.DeletePropagationBackground
	}
	return nil
}

// restoreConversionData restores the fields ConvertFrom stashed in the
// ConversionDataAnnotationKey annotation and removes the annotation from dst.
func restoreConversionData(src *Object, dst *v1alpha2.Object) error {
	raw, ok := src.Annotations[ConversionDataAnnotationKey]
	if !ok {
		return nil
	}
	dst.Annotations = maps.Clone(src.Annotations)
	delete(dst.Annotations, ConversionDataAnnotationKey)

	cd := conversionData{}
	if err := json.Unmarshal([]byte(raw), &cd); err != nil {
		return errors.Wrap(err, "cannot unmarshal Object conversion data annotation")
	}
	dst.Spec.ForProvider.DeletionPropagationPolicy = cd.DeletionPropagationPolicy
	dst.Spec.Readiness.CelQuery = cd.CelQuery
	if cd.ManagementPolicies != nil && cd.ManagementPolicy == src.Spec.ManagementPolicy {
		dst.Spec.ManagementPolicies = *cd.ManagementPolicies
	}
	return nil
}

// managementPoliciesFrom maps a v1alpha1 management policy to v1alpha2
// management policies.
func managementPoliciesFrom(p ManagementPolicy) (xpv2.ManagementPolicies, error) {
	switch p {
	case Default, "":
		return xpv2.ManagementPolicies{xpv2.ManagementActionAll}, nil
	case ObserveCreateUpdate:
		return xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate}, nil
	case ObserveDelete:
		return xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionDelete}, nil
	case Observe:
		return xpv2.ManagementPolicies{xpv2.ManagementActionObserve}, nil
	default:
		return nil, errors.Errorf("unknown management policy: %v", p)
	}
}

// ConvertFrom converts from the Hub version (v1alpha2) to this version.
func (dst *Object) ConvertFrom(srcRaw conversion.Hub) error { //nolint:gocyclo // We want to use different names for receiver parameter to be more clear.
	src := srcRaw.(*v1alpha2.Object)

	// copy identical fields
	dst.ObjectMeta = src.ObjectMeta
	dst.Status = ObjectStatus{
		ManagedResourceStatus: src.Status.ManagedResourceStatus,
		AtProvider: ObjectObservation{
			Manifest: src.Status.AtProvider.Manifest,
		},
	}

	connectionDetails := make([]ConnectionDetail, 0, len(src.Spec.ConnectionDetails))
	for _, cd := range src.Spec.ConnectionDetails {
		connectionDetails = append(connectionDetails, ConnectionDetail{
			ObjectReference:       cd.ObjectReference,
			ToConnectionSecretKey: cd.ToConnectionSecretKey,
		})
	}

	references := make([]Reference, 0, len(src.Spec.References))
	for _, r := range src.Spec.References {
		ref := Reference{}
		if r.DependsOn != nil {
			ref.DependsOn = &DependsOn{
				APIVersion: r.DependsOn.APIVersion,
				Kind:       r.DependsOn.Kind,
				Name:       r.DependsOn.Name,
				Namespace:  r.DependsOn.Namespace,
			}
		}
		if r.PatchesFrom != nil {
			ref.PatchesFrom = &PatchesFrom{
				DependsOn: DependsOn{
					APIVersion: r.PatchesFrom.APIVersion,
					Kind:       r.PatchesFrom.Kind,
					Name:       r.PatchesFrom.Name,
					Namespace:  r.PatchesFrom.Namespace,
				},
				FieldPath: r.PatchesFrom.FieldPath,
			}
		}
		ref.ToFieldPath = r.ToFieldPath
		references = append(references, ref)
	}

	dst.Spec = ObjectSpec{
		ResourceSpec: ResourceSpec{
			WriteConnectionSecretToReference: src.GetWriteConnectionSecretToReference(),
			ProviderConfigReference:          src.GetProviderConfigReference(),
			DeletionPolicy:                   src.GetDeletionPolicy(),
		},
		ConnectionDetails: connectionDetails,
		ForProvider: ObjectParameters{
			Manifest: src.Spec.ForProvider.Manifest,
		},
		References: references,
		Readiness: Readiness{
			Policy: ReadinessPolicy(src.Spec.Readiness.Policy),
		},
		Watch: src.Spec.Watch,
	}
	dst.Spec.ManagementPolicy = managementPolicyFrom(src)

	return stashConversionData(src, dst)
}

// stashConversionData records the v1alpha2 values that the v1alpha1 view in
// dst doesn't represent in the ConversionDataAnnotationKey annotation. The
// annotation is only added when there is such a value. An annotation stored
// on src didn't come from this conversion, since ConvertTo removes it from
// v1alpha1 writes, so it's always dropped.
func stashConversionData(src *v1alpha2.Object, dst *Object) error {
	// dst shares the annotations map with src after the ObjectMeta copy.
	dst.Annotations = maps.Clone(src.Annotations)
	delete(dst.Annotations, ConversionDataAnnotationKey)

	cd := conversionData{CelQuery: src.Spec.Readiness.CelQuery}
	if p := src.Spec.ForProvider.DeletionPropagationPolicy; p != metav1.DeletePropagationBackground {
		cd.DeletionPropagationPolicy = p
	}
	derived, err := managementPoliciesFrom(dst.Spec.ManagementPolicy)
	if err != nil {
		return err
	}
	if policies := src.GetManagementPolicies(); policies != nil && !slices.Equal(policies, derived) {
		cd.ManagementPolicies = &policies
		cd.ManagementPolicy = dst.Spec.ManagementPolicy
	}
	if cd.empty() {
		return nil
	}

	raw, err := json.Marshal(cd)
	if err != nil {
		return errors.Wrap(err, "cannot marshal Object conversion data annotation")
	}
	if dst.Annotations == nil {
		dst.Annotations = map[string]string{}
	}
	dst.Annotations[ConversionDataAnnotationKey] = string(raw)
	return nil
}

// managementPolicyFrom maps v1alpha2 management policies to the closest
// v1alpha1 management policy.
func managementPolicyFrom(src *v1alpha2.Object) ManagementPolicy { //nolint:gocyclo // One case per v1alpha1 management policy.
	// Policies are unset and the object is not yet created.
	// As the managementPolicies would default to ["*"], we can set
	// the management policy to Default.
	if src.GetManagementPolicies() == nil && src.CreationTimestamp.IsZero() {
		return Default
	}

	// handle management policies migration
	policySet := sets.New[xpv2.ManagementAction](src.GetManagementPolicies()...)

	switch {
	case policySet.Has(xpv2.ManagementActionAll):
		return Default
	case policySet.HasAll(xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionDelete):
		return Default
	case policySet.HasAll(xpv2.ManagementActionObserve, xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate) &&
		!policySet.Has(xpv2.ManagementActionDelete):
		return ObserveCreateUpdate
	case policySet.HasAll(xpv2.ManagementActionObserve, xpv2.ManagementActionDelete) &&
		!policySet.HasAny(xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate):
		return ObserveDelete
	case policySet.Has(xpv2.ManagementActionObserve) &&
		!policySet.HasAny(xpv2.ManagementActionCreate, xpv2.ManagementActionUpdate, xpv2.ManagementActionDelete):
		return Observe
	default:
		// Other combinations of v1alpha2 management policies have no
		// v1alpha1 equivalent. They are shown as Default, the value the
		// v1alpha1 schema defaults an empty managementPolicy to, so that the
		// API server's defaulting of a v1alpha1 write changes nothing. The
		// exact policies are kept in the conversion data annotation.
		return Default
	}
}
