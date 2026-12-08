/*
Copyright 2021 The Crossplane Authors.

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

package object

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	objv1alpha1 "github.com/crossplane-contrib/provider-kubernetes/apis/namespaced/object/v1alpha1"
	kubernetesv1alpha1 "github.com/crossplane-contrib/provider-kubernetes/apis/namespaced/v1alpha1"
	pcontroller "github.com/crossplane-contrib/provider-kubernetes/internal/controller"
	"github.com/crossplane-contrib/provider-kubernetes/internal/controller/namespaced/object/fake"
	kubeclient "github.com/crossplane-contrib/provider-kubernetes/pkg/kube/client"
	kconfig "github.com/crossplane-contrib/provider-kubernetes/pkg/kube/config"
)

const (
	providerName = "kubernetes-test"

	testObjectName          = "test-object"
	testNamespace           = "test-namespace"
	testReferenceObjectName = "test-ref-object"
	testSecretName          = "testcreds"

	externalResourceName = "crossplane-system"

	someUID = "some-uid"

	// testSecretData is the value of the key password of the Secret
	// testSecretName. It decodes to s3cr3t-value.
	testSecretData = "czNjcjN0LXZhbHVl"
)

var (
	externalResourceRaw = []byte(fmt.Sprintf(`{
		"apiVersion": "v1",
		"kind": "Namespace",
		"metadata": {
			"name": %q
		}
	}`, externalResourceName))

	errBoom = errors.New("boom")

	configMapRaw = []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}`)
)

type notKubernetesObject struct {
	resource.Managed
}

type (
	kubernetesObjectModifier func(obj *objv1alpha1.Object)
	externalResourceModifier func(res *unstructured.Unstructured)
)

func kubernetesObject(om ...kubernetesObjectModifier) *objv1alpha1.Object {
	o := &objv1alpha1.Object{
		TypeMeta: metav1.TypeMeta{
			APIVersion: objv1alpha1.SchemeGroupVersion.String(),
			Kind:       objv1alpha1.ObjectKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      testObjectName,
			Namespace: testNamespace,
		},
		Spec: objv1alpha1.ObjectSpec{
			ManagedResourceSpec: xpv2.ManagedResourceSpec{
				ProviderConfigReference: &xpv2.ProviderConfigReference{
					Name: providerName,
					Kind: "ProviderConfig",
				},
				ManagementPolicies: xpv2.ManagementPolicies{xpv2.ManagementActionAll},
			},
			ForProvider: objv1alpha1.ObjectParameters{
				Manifest: runtime.RawExtension{Raw: externalResourceRaw},
			},
		},
		Status: objv1alpha1.ObjectStatus{},
	}

	for _, m := range om {
		m(o)
	}

	return o
}

func externalResource(rm ...externalResourceModifier) *unstructured.Unstructured {
	res := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]interface{}{
				"name": externalResourceName,
			},
		},
	}

	for _, m := range rm {
		m(res)
	}

	return res
}

func objectReferences() []objv1alpha1.Reference {
	dependsOn := objv1alpha1.DependsOn{
		APIVersion: objv1alpha1.SchemeGroupVersion.String(),
		Kind:       objv1alpha1.ObjectKind,
		Name:       testReferenceObjectName,
		Namespace:  testNamespace,
	}
	ref := []objv1alpha1.Reference{
		{
			PatchesFrom: &objv1alpha1.PatchesFrom{
				DependsOn: dependsOn,
			},
		},
		{
			DependsOn: &dependsOn,
		},
	}
	return ref
}

func referenceObject(rm ...externalResourceModifier) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": objv1alpha1.SchemeGroupVersion.String(),
			"kind":       objv1alpha1.ObjectKind,
			"metadata": map[string]interface{}{
				"name":      testReferenceObjectName,
				"namespace": testNamespace,
			},
			"spec": map[string]interface{}{
				"forProvider": map[string]interface{}{
					"manifest": map[string]interface{}{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata": map[string]interface{}{
							"namespace": testNamespace,
							"labels": map[string]interface{}{
								"app": "foo",
							},
						},
					},
				},
			},
		},
	}

	for _, m := range rm {
		m(obj)
	}

	return obj
}

func referenceObjectWithFinalizer(val interface{}) *unstructured.Unstructured {
	res := referenceObject(func(res *unstructured.Unstructured) {
		metadata := res.Object["metadata"].(map[string]interface{})
		metadata["finalizers"] = []interface{}{val}
	})
	return res
}

// secretReference returns a reference that patches the key password of the
// Secret testSecretName into the given path of the manifest.
func secretReference(toFieldPath string) objv1alpha1.Reference {
	return objv1alpha1.Reference{
		PatchesFrom: &objv1alpha1.PatchesFrom{
			DependsOn: objv1alpha1.DependsOn{
				APIVersion: "v1",
				Kind:       "Secret",
				Name:       testSecretName,
				Namespace:  testNamespace,
			},
			FieldPath: ptr.To("data.password"),
		},
		ToFieldPath: ptr.To(toFieldPath),
	}
}

// labelReference returns a reference that patches the label app of the Object
// testReferenceObjectName into data.app of the manifest.
func labelReference() objv1alpha1.Reference {
	ref := objectReferences()[0]
	ref.PatchesFrom.FieldPath = ptr.To("spec.forProvider.manifest.metadata.labels.app")
	ref.ToFieldPath = ptr.To("data.app")
	return ref
}

func referencedSecret() *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]interface{}{
				"name":      testSecretName,
				"namespace": testNamespace,
			},
			"data": map[string]interface{}{
				"password": testSecretData,
			},
		},
	}
}

// configMap returns the object configMapRaw describes, with the given data.
func configMap(data map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]interface{}{
				"name": "cm",
			},
			"data": data,
		},
	}
}

// equateManifests compares manifests by their JSON content.
func equateManifests() cmp.Option {
	return cmp.Transformer("Manifest", func(r runtime.RawExtension) interface{} {
		var v interface{}
		if err := json.Unmarshal(r.Raw, &v); err != nil {
			return string(r.Raw)
		}
		return v
	})
}

// observedLogger records the observed objects that are logged at debug level.
type observedLogger struct {
	logging.Logger
	observed []interface{}
}

func (l *observedLogger) Debug(_ string, keysAndValues ...interface{}) {
	for i := 0; i+1 < len(keysAndValues); i += 2 {
		if keysAndValues[i] == "observed" {
			l.observed = append(l.observed, keysAndValues[i+1])
		}
	}
}

func TestConnect(t *testing.T) {
	providerConfig := kubernetesv1alpha1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: providerName},
		Spec: kconfig.ProviderConfigSpec{
			Credentials: kconfig.ProviderCredentials{},
			Identity: &kconfig.Identity{
				Type: kconfig.IdentityTypeGoogleApplicationCredentials,
			},
		},
	}

	providerConfigGoogleInjectedIdentity := *providerConfig.DeepCopy()
	providerConfigGoogleInjectedIdentity.Spec.Identity.Source = xpv2.CredentialsSourceInjectedIdentity

	providerConfigAzure := &kubernetesv1alpha1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: providerName},
		Spec: kconfig.ProviderConfigSpec{
			Credentials: kconfig.ProviderCredentials{
				Source: xpv2.CredentialsSourceNone,
			},
			Identity: &kconfig.Identity{
				Type: kconfig.IdentityTypeAzureServicePrincipalCredentials,
				ProviderCredentials: kconfig.ProviderCredentials{
					Source: xpv2.CredentialsSourceNone,
				},
			},
		},
	}

	providerConfigAzureInjectedIdentity := *providerConfigAzure.DeepCopy()
	providerConfigAzureInjectedIdentity.Spec.Identity.Source = xpv2.CredentialsSourceInjectedIdentity

	providerConfigUnknownIdentitySource := *providerConfigAzure.DeepCopy()
	providerConfigUnknownIdentitySource.Spec.Identity.Type = "foo"

	type args struct {
		client            client.Client
		clientForProvider client.Client
		usage             modernTracker
		mg                resource.Managed
	}
	type want struct {
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"FailedToTrackUsage": {
			args: args{
				usage: modernTrackerFn(func(ctx context.Context, mg resource.ModernManaged) error { return errBoom }),
				mg:    kubernetesObject(),
			},
			want: want{
				err: errors.Wrap(errBoom, errTrackPCUsage),
			},
		},
		"Success": {
			args: args{
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						*obj.(*kubernetesv1alpha1.ProviderConfig) = providerConfig
						return nil
					}),
				},
				usage: modernTrackerFn(func(ctx context.Context, mg resource.ModernManaged) error { return nil }),
				mg:    kubernetesObject(),
			},
			want: want{
				err: nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := &connector{
				logger: logging.NewNopLogger(),
				kube:   tc.args.client,
				clientBuilder: kubeclient.BuilderFn(func(ctx context.Context, pc kconfig.ProviderConfigSpec) (client.Client, *rest.Config, error) {
					return tc.args.clientForProvider, nil, nil
				}),
				usage: tc.usage,
			}
			_, gotErr := c.Connect(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("Connect(...): -want error, +got error: %s", diff)
			}
		})
	}
}

func TestObserve(t *testing.T) {
	type args struct {
		client          resource.ClientApplicator
		syncer          ResourceSyncer
		mg              resource.Managed
		sanitizeSecrets bool
	}
	type want struct {
		out managed.ExternalObservation
		err error
		mg  resource.Managed
	}
	deleted := metav1.Now()
	observedConfigMap := configMap(map[string]interface{}{"key": "observed"})
	observedConfigMapRaw := []byte(`{"apiVersion":"v1","data":{"key":"observed"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
	observedNamespacedConfigMap := observedConfigMap.DeepCopy()
	observedNamespacedConfigMap.SetNamespace("default")
	observedNamespacedConfigMapRaw := []byte(`{"apiVersion":"v1","data":{"key":"observed"},"kind":"ConfigMap","metadata":{"name":"cm","namespace":"default"}}`)
	endpointSliceRaw := []byte(`{
		"apiVersion": "discovery.k8s.io/v1",
		"kind": "EndpointSlice",
		"metadata": {"name": "backend-abc", "namespace": "workload", "labels": {"kubernetes.io/service-name": "backend"}},
		"addressType": "IPv4",
		"endpoints": [{"addresses": ["192.0.2.10"], "conditions": {"ready": true}}],
		"ports": [{"name": "http", "protocol": "TCP", "port": 8080}]
	}`)
	endpointSlice := &unstructured.Unstructured{}
	if err := json.Unmarshal(endpointSliceRaw, endpointSlice); err != nil {
		t.Fatal(err)
	}
	duplicateEnvDeploymentRaw := []byte(`{
		"apiVersion": "apps/v1",
		"kind": "Deployment",
		"metadata": {"name": "backend", "namespace": "workload"},
		"spec": {
			"selector": {"matchLabels": {"app": "backend"}},
			"template": {
				"metadata": {"labels": {"app": "backend"}},
				"spec": {"containers": [{
					"name": "backend", "image": "nginx:1.27",
					"env": [{"name": "MODE", "value": "first"}, {"name": "MODE", "value": "second"}]
				}]}
			}
		},
		"status": {"conditions": [{"type": "Available", "status": "False"}]}
	}`)
	duplicateEnvDeployment := &unstructured.Unstructured{}
	if err := json.Unmarshal(duplicateEnvDeploymentRaw, duplicateEnvDeployment); err != nil {
		t.Fatal(err)
	}
	observeOnlyObject := func(raw []byte, modifiers ...kubernetesObjectModifier) *objv1alpha1.Object {
		obj := kubernetesObject(func(obj *objv1alpha1.Object) {
			obj.Spec.ForProvider.Manifest.Raw = raw
			obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve}
		})
		for _, modify := range modifiers {
			modify(obj)
		}
		return obj
	}
	withObservedManifest := func(obj *objv1alpha1.Object, raw []byte, conditions ...xpv2.Condition) *objv1alpha1.Object {
		obj = obj.DeepCopy()
		obj.Status.AtProvider.Manifest.Raw = raw
		obj.Status.SetConditions(conditions...)
		return obj
	}
	readObject := func(current *unstructured.Unstructured) resource.ClientApplicator {
		return resource.ClientApplicator{Client: &test.MockClient{
			MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
				if key != (client.ObjectKey{Name: current.GetName(), Namespace: current.GetNamespace()}) {
					return kerrors.NewNotFound(schema.GroupResource{}, key.Name)
				}
				*obj.(*unstructured.Unstructured) = *current.DeepCopy()
				return nil
			},
		}}
	}
	denied := kerrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "cm", errBoom)
	getDesiredState := func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
		return nil, denied
	}
	referenceSyncer := &fake.ResourceSyncer{
		GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
			return nil, errBoom
		},
		GetDesiredStateFn: getDesiredState,
	}
	comparisonSyncer := &fake.ResourceSyncer{
		GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
			return current, nil
		},
		GetDesiredStateFn: getDesiredState,
	}
	upToDate := managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ConnectionDetails: managed.ConnectionDetails{}}
	identityObject := observeOnlyObject(configMapRaw)
	namespacedObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm","namespace":"default"}}`))
	defaultNameObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"default"}}`), func(obj *objv1alpha1.Object) {
		obj.SetName("cm")
	})
	sliceObject := observeOnlyObject([]byte(`{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSlice","metadata":{"name":"backend-abc","namespace":"workload"}}`))
	collectionSliceObject := sliceObject.DeepCopy()
	collectionSliceObject.SetLabels(map[string]string{"kubernetes.crossplane.io/owned-by-collection": "backend-slices", "test.example/team": "networking"})
	collectionSliceObject.SetAnnotations(map[string]string{"test.example/purpose": "endpoint-discovery"})
	deploymentObject := observeOnlyObject([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"backend","namespace":"workload"}}`), func(obj *objv1alpha1.Object) {
		obj.Spec.Readiness.Policy = objv1alpha1.ReadinessPolicyAllTrue
	})
	patchedObject := observeOnlyObject(configMapRaw, func(obj *objv1alpha1.Object) {
		obj.Spec.References = []objv1alpha1.Reference{labelReference()}
	})
	resolvedPatchedObject := patchedObject.DeepCopy()
	resolvedPatchedObject.Spec.ForProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"app":"foo"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
	dataObject := observeOnlyObject([]byte(`{"apiVersion":"v1","data":{"key":"desired"},"kind":"ConfigMap","metadata":{"name":"cm"}}`))
	labelObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"labels":{"app":"desired"},"name":"cm"}}`))
	annotationObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"annotations":{"app":"desired"},"name":"cm"}}`))
	emptySpecObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"spec":{}}`))
	nullSpecObject := observeOnlyObject([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"spec":null}`))
	createObject := observeOnlyObject(configMapRaw, func(obj *objv1alpha1.Object) {
		obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate}
	})
	updateObject := observeOnlyObject(configMapRaw, func(obj *objv1alpha1.Object) {
		obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate}
	})
	allObject := observeOnlyObject(configMapRaw, func(obj *objv1alpha1.Object) {
		obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionAll}
	})
	errTargetNotFound := kerrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, externalResourceName)
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"NoKubernetesObjectExists": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(kerrors.NewNotFound(schema.GroupResource{}, "")),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				err: nil,
			},
		},
		"MissingTargetObserveOnly": {
			reason: "An Object that can't create its missing target should become unavailable and drop its last observed copy.",
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve}
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errTargetNotFound),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve}
					obj.Status.SetConditions(xpv2.Unavailable().WithMessage(errTargetNotFound.Error()))
				}),
			},
		},
		"MissingTargetObserveUpdate": {
			reason: "An Object that can update but not create its missing target should become unavailable and drop its last observed copy.",
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate}
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errTargetNotFound),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionUpdate}
					obj.Status.SetConditions(xpv2.Unavailable().WithMessage(errTargetNotFound.Error()))
				}),
			},
		},
		"MissingTargetObserveCreate": {
			reason: "An Object that can create its missing target should keep its conditions and last observed copy.",
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate}
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errTargetNotFound),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve, xpv2.ManagementActionCreate}
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
			},
		},
		"MissingTargetAllPolicies": {
			reason: "An Object with all management policies should keep its conditions and last observed copy when its target is missing.",
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errTargetNotFound),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Status.AtProvider.Manifest.Raw = externalResourceRaw
					obj.Status.SetConditions(xpv2.Available())
				}),
			},
		},
		"NotAValidManifest": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{"test": "not-a-valid-manifest"}`)
				}),
			},
			want: want{
				err: errors.Wrap(errors.Errorf(`Object 'Kind' is missing in '{"test": "not-a-valid-manifest"}'`), errUnmarshalTemplate),
			},
		},
		"FailedToGet": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errBoom),
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errGetObject),
			},
		},
		"NotUpToDate": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *externalResource(func(res *unstructured.Unstructured) {
								res.SetLabels(map[string]string{"a-new-label": "foo"})
							})
							return nil
						}),
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: false},
				err: nil,
			},
		},
		"UpToDate": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *externalResource()
							return nil
						}),
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{
					ResourceExists:    true,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				err: nil,
			},
		},
		"FailedToPatchFieldFromReferenceObject": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
					obj.Spec.References[0].PatchesFrom.FieldPath = ptr.To("nonexistent_field")
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *referenceObject()
							return nil
						}),
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(errors.Errorf(`nonexistent_field: no such field`),
						errPatchFromReferencedResource), errResolveResourceReferences),
			},
		},
		"NoReferenceObjectExists": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(errBoom),
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(errBoom,
						errGetReferencedResource), errResolveResourceReferences),
			},
		},
		"NoExternalResourceExistsIfObjectWasDeleted": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testReferenceObjectName:
								*obj.(*unstructured.Unstructured) = *referenceObject()
								return nil
							case externalResourceName:
								return kerrors.NewNotFound(schema.GroupResource{}, "")
							}
							return errBoom
						},
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: false},
				err: nil,
			},
		},
		"ReferenceToObject": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testReferenceObjectName:
								*obj.(*unstructured.Unstructured) = *referenceObject()
								return nil
							case externalResourceName:
								*obj.(*unstructured.Unstructured) = *externalResource()
								return nil
							}
							return errBoom
						},
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{
					ResourceExists:    true,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				err: nil,
			},
		},
		"ConnectionDetails": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
					obj.Spec.ConnectionDetails = []objv1alpha1.ConnectionDetail{
						{
							ObjectReference: corev1.ObjectReference{
								Kind:       "Secret",
								Namespace:  testNamespace,
								Name:       testSecretName,
								APIVersion: "v1",
								FieldPath:  "data.db-password",
							},
							ToConnectionSecretKey: "password",
						},
					}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case externalResourceName:
								*obj.(*unstructured.Unstructured) = *externalResource()
							case testSecretName:
								*obj.(*unstructured.Unstructured) = unstructured.Unstructured{
									Object: map[string]interface{}{
										"data": map[string]interface{}{
											"db-password": "MTIzNDU=",
										},
									},
								}
							}
							return nil
						},
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{
					ResourceExists:    true,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{"password": []byte("12345")},
				},
				err: nil,
			},
		},
		"FailedToGetConnectionDetails": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
					obj.Spec.ConnectionDetails = []objv1alpha1.ConnectionDetail{
						{
							ObjectReference: corev1.ObjectReference{
								Kind:       "Secret",
								Namespace:  testNamespace,
								Name:       testSecretName,
								APIVersion: "v1",
								FieldPath:  "data.db-password",
							},
							ToConnectionSecretKey: "password",
						},
					}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case externalResourceName:
								*obj.(*unstructured.Unstructured) = *externalResource()
							case testSecretName:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				err: errors.Wrap(errors.Wrap(errBoom, errGetObject), errGetConnectionDetails),
			},
		},
		"SkipConnectionDetailsIfObjectWasDeleted": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					obj.Spec.ConnectionDetails = []objv1alpha1.ConnectionDetail{
						{
							ObjectReference: corev1.ObjectReference{
								Kind:       "Secret",
								Namespace:  testNamespace,
								Name:       testSecretName,
								APIVersion: "v1",
								FieldPath:  "data.db-password",
							},
							ToConnectionSecretKey: "password",
						},
					}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case externalResourceName:
								*obj.(*unstructured.Unstructured) = *externalResource()
							case testSecretName:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
				},
				err: nil,
			},
		},
		"Observe Only - up to date by default": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ManagementPolicies = xpv2.ManagementPolicies{xpv2.ManagementActionObserve}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *externalResource()
							return nil
						}),
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: true, ConnectionDetails: managed.ConnectionDetails{}},
				err: nil,
			},
		},
		"ReferenceOnlyIdentity": {
			reason: "An identity-only observer should publish the live resource without extracting or computing desired state.",
			args: args{
				mg:     identityObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(identityObject, observedConfigMapRaw, xpv2.Available())},
		},
		"ReferenceOnlyNamespace": {
			reason: "The target namespace is part of its identity.",
			args: args{
				mg:     namespacedObject.DeepCopy(),
				client: readObject(observedNamespacedConfigMap),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(namespacedObject, observedNamespacedConfigMapRaw, xpv2.Available())},
		},
		"ReferenceOnlyDefaultName": {
			reason: "An omitted target name should default to the Object name before checking its identity.",
			args: args{
				mg:     defaultNameObject.DeepCopy(),
				client: readObject(observedNamespacedConfigMap),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(defaultNameObject, observedNamespacedConfigMapRaw, xpv2.Available())},
		},
		"ReferenceOnlySelectedEndpointSlice": {
			reason: "A collection child should publish the full selected EndpointSlice without computing comparison state.",
			args: args{
				mg:     sliceObject.DeepCopy(),
				client: readObject(endpointSlice),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(sliceObject, endpointSliceRaw, xpv2.Available())},
		},
		"ReferenceOnlyEndpointSliceCollectionMetadata": {
			reason: "Labels and annotations on the child Object do not add desired fields to its manifest.",
			args: args{
				mg:     collectionSliceObject.DeepCopy(),
				client: readObject(endpointSlice),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(collectionSliceObject, endpointSliceRaw, xpv2.Available())},
		},
		"ReferenceOnlyDuplicateEnvDeployment": {
			reason: "An identity-only observer should skip SSA extraction even when the live Deployment has duplicate env names, while preserving derived readiness.",
			args: args{
				mg:     deploymentObject.DeepCopy(),
				client: readObject(duplicateEnvDeployment),
				syncer: referenceSyncer,
			},
			want: want{out: upToDate, mg: withObservedManifest(deploymentObject, duplicateEnvDeploymentRaw, xpv2.Unavailable())},
		},
		"ReferenceAddsDesiredData": {
			reason: "Reference resolution should add desired data before checking whether the manifest is identity-only.",
			args: args{
				mg: patchedObject.DeepCopy(),
				client: resource.ClientApplicator{Client: &test.MockClient{
					MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						switch key.Name {
						case testReferenceObjectName:
							*obj.(*unstructured.Unstructured) = *referenceObject()
						case "cm":
							*obj.(*unstructured.Unstructured) = *observedConfigMap.DeepCopy()
						default:
							return errBoom
						}
						return nil
					},
				}},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: comparisonSyncer.GetObservedStateFn,
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if diff := cmp.Diff(configMap(map[string]interface{}{"app": "foo"}), manifest); diff != "" {
							t.Errorf("GetDesiredState(...): -want resolved manifest, +got manifest:\n%s", diff)
						}
						return nil, denied
					},
				},
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(resolvedPatchedObject, observedConfigMapRaw)},
		},
		"ObserveOnlyDesiredData": {
			reason: "Desired data should retain the desired-state comparison.",
			args: args{
				mg:     dataObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(dataObject, observedConfigMapRaw)},
		},
		"ObserveOnlyDesiredLabel": {
			reason: "Desired labels should retain the desired-state comparison.",
			args: args{
				mg:     labelObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(labelObject, observedConfigMapRaw)},
		},
		"ObserveOnlyDesiredAnnotation": {
			reason: "Desired annotations should retain the desired-state comparison.",
			args: args{
				mg:     annotationObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(annotationObject, observedConfigMapRaw)},
		},
		"ObserveOnlyEmptySpec": {
			reason: "An empty spec should retain the desired-state comparison.",
			args: args{
				mg:     emptySpecObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(emptySpecObject, observedConfigMapRaw)},
		},
		"ObserveOnlyNullSpec": {
			reason: "A null spec should retain the desired-state comparison.",
			args: args{
				mg:     nullSpecObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(nullSpecObject, observedConfigMapRaw)},
		},
		"IdentityWithCreate": {
			reason: "Create should retain the desired-state comparison even for an identity-only manifest.",
			args: args{
				mg:     createObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(createObject, observedConfigMapRaw)},
		},
		"IdentityWithUpdate": {
			reason: "Update should retain the desired-state comparison even for an identity-only manifest.",
			args: args{
				mg:     updateObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(updateObject, observedConfigMapRaw)},
		},
		"IdentityWithAll": {
			reason: "All should retain the desired-state comparison even for an identity-only manifest.",
			args: args{
				mg:     allObject.DeepCopy(),
				client: readObject(observedConfigMap),
				syncer: comparisonSyncer,
			},
			want: want{err: errors.Wrap(denied, errGetDesiredState), mg: withObservedManifest(allObject, observedConfigMapRaw)},
		},
		"SanitizeSecretsKeepsSecretValuesOutOfObject": {
			reason: "Values read from a Secret should only be in the manifest that is compared and applied, not in the Object or its status, while other references are patched into the Object as before.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{labelReference(), secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: fmt.Sprintf("object.data.password == %q", testSecretData),
					}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testReferenceObjectName:
								*obj.(*unstructured.Unstructured) = *referenceObject()
							case testSecretName:
								*obj.(*unstructured.Unstructured) = *referencedSecret()
							case "cm":
								cm := configMap(map[string]interface{}{"app": "foo", "password": testSecretData})
								cm.SetAnnotations(map[string]string{
									corev1.LastAppliedConfigAnnotation: fmt.Sprintf(`{"apiVersion":"v1","data":{"app":"foo","password":%q},"kind":"ConfigMap","metadata":{"name":"cm"}}`, testSecretData),
								})
								*obj.(*unstructured.Unstructured) = *cm
							default:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &PatchingResourceSyncer{},
			},
			want: want{
				out: managed.ExternalObservation{
					ResourceExists:    true,
					ResourceUpToDate:  true,
					ConnectionDetails: managed.ConnectionDetails{},
				},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"app":"foo"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
					obj.Spec.References = []objv1alpha1.Reference{labelReference(), secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: fmt.Sprintf("object.data.password == %q", testSecretData),
					}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"app":"foo","password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
					obj.Status.SetConditions(xpv2.Available())
				}),
			},
		},
		"SanitizeSecretsDisabledPatchesSecretValueIntoObject": {
			reason: "Without sanitizeSecrets, values read from a Secret should still be patched into the Object, as before.",
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testSecretName:
								*obj.(*unstructured.Unstructured) = *referencedSecret()
							case "cm":
								*obj.(*unstructured.Unstructured) = *configMap(map[string]interface{}{"password": testSecretData})
							default:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &PatchingResourceSyncer{},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: true},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","data":{"password":%q},"kind":"ConfigMap","metadata":{"name":"cm"}}`, testSecretData))
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Status.AtProvider.Manifest.Raw = []byte(fmt.Sprintf(`{"apiVersion":"v1","data":{"password":%q},"kind":"ConfigMap","metadata":{"name":"cm"}}`, testSecretData))
				}),
			},
		},
		"SanitizeSecretsRedactsSecretValueElsewhereInStatus": {
			reason: "A value read from a Secret should be redacted from status also where the target holds it at another path, e.g. after a mutating admission.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testSecretName:
								*obj.(*unstructured.Unstructured) = *referencedSecret()
							case "cm":
								*obj.(*unstructured.Unstructured) = *configMap(map[string]interface{}{"password": testSecretData, "copy": testSecretData})
							default:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &PatchingResourceSyncer{},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: true},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"copy":"<redacted>","password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
				}),
			},
		},
		"SanitizeSecretsRejectsSecretValueInMetadata": {
			reason: "A value read from a Secret should not be patched into the name of the manifest, which deleting the object needs.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = []objv1alpha1.Reference{secretReference("metadata.name")}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							if key.Name == testSecretName {
								*obj.(*unstructured.Unstructured) = *referencedSecret()
								return nil
							}
							return kerrors.NewNotFound(schema.GroupResource{}, "")
						},
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(
						errors.Wrapf(pcontroller.ValidateSecretSourcedPath("metadata.name"), errFmtSecretReference, 0, testNamespace, testSecretName),
						errPatchFromReferencedResource), errResolveResourceReferences),
			},
		},
		"SanitizeSecretsScrubsErrorsAndConditions": {
			reason: "Values read from a Secret should be scrubbed from returned errors and condition messages.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: `timestamp(object.data.password) > timestamp("2020-01-01T00:00:00Z")`,
					}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							switch key.Name {
							case testSecretName:
								*obj.(*unstructured.Unstructured) = *referencedSecret()
							case "cm":
								*obj.(*unstructured.Unstructured) = *configMap(map[string]interface{}{"password": testSecretData})
							default:
								return errBoom
							}
							return nil
						},
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return nil, errors.Errorf(`ConfigMap "cm" is invalid: data.password: Invalid value: %q (s3cr3t-value)`, testSecretData)
					},
				},
			},
			want: want{
				err: errors.New(`cannot get desired state: ConfigMap "cm" is invalid: data.password: Invalid value: "<redacted>" (<redacted>)`),
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: `timestamp(object.data.password) > timestamp("2020-01-01T00:00:00Z")`,
					}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
					obj.Status.SetConditions(xpv2.Unavailable().WithMessage(`failed to eval the program: invalid RFC 3339 timestamp "<redacted>"`))
				}),
			},
		},
		"SanitizeSecretsKeepsStatusIfObjectWasDeleted": {
			reason: "While the Object is being deleted, references are not resolved, so the values read from a Secret are unknown: the last observed manifest should be kept, as the target may hold the values elsewhere, while readiness is still updated.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.DeletionTimestamp = &deleted
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: fmt.Sprintf("object.data.copy == %q", testSecretData),
					}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							if key.Name == "cm" {
								*obj.(*unstructured.Unstructured) = *configMap(map[string]interface{}{"password": testSecretData, "copy": testSecretData})
								return nil
							}
							return errBoom
						},
					},
				},
				syncer: &fake.ResourceSyncer{
					GetObservedStateFn: func(ctx context.Context, obj *objv1alpha1.Object, current *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return current, nil
					},
					GetDesiredStateFn: func(ctx context.Context, obj *objv1alpha1.Object, manifest *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return manifest, nil
					},
				},
			},
			want: want{
				out: managed.ExternalObservation{ResourceExists: true, ResourceUpToDate: false},
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.DeletionTimestamp = &deleted
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Spec.Readiness = objv1alpha1.Readiness{
						Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
						CelQuery: fmt.Sprintf("object.data.copy == %q", testSecretData),
					}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
					obj.Status.SetConditions(xpv2.Available())
				}),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &external{
				logger:          logging.NewNopLogger(),
				client:          tc.args.client,
				localClient:     tc.args.client.Client,
				syncer:          tc.args.syncer,
				sanitizeSecrets: tc.args.sanitizeSecrets,
			}
			got, gotErr := e.Observe(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("e.Observe(...): -want error, +got error: %s", diff)
			}

			if diff := cmp.Diff(tc.want.out, got); diff != "" {
				t.Fatalf("e.Observe(...): -want out, +got out: %s", diff)
			}

			if tc.want.mg != nil {
				if diff := cmp.Diff(tc.want.mg, tc.args.mg, equateManifests(), test.EquateConditions(), cmpopts.IgnoreFields(xpv2.Condition{}, "LastTransitionTime")); diff != "" {
					t.Errorf("%s\ne.Observe(...): -want managed resource, +got managed resource: %s", tc.reason, diff)
				}
			}
		})
	}
}

func TestCreate(t *testing.T) {
	type args struct {
		mg               resource.Managed
		syncer           ResourceSyncer
		client           client.Client
		sanitizeSecrets  bool
		resolvedManifest []byte
	}
	type want struct {
		out managed.ExternalCreation
		err error
		mg  resource.Managed
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"NotAValidManifest": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{"test": "not-a-valid-manifest"}`)
				}),
			},
			want: want{
				err: errors.Wrap(errors.Errorf(`Object 'Kind' is missing in '{"test": "not-a-valid-manifest"}'`), errUnmarshalTemplate),
			},
		},
		"FailedToCreate": {
			args: args{
				mg: kubernetesObject(),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return nil, errBoom
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errCreateObject),
			},
		},
		"SuccessDefaultsToObjectName": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{
				    "apiVersion": "v1",
				    "kind": "Namespace" }`)
				}),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if desired.GetName() != testObjectName {
							t.Errorf("Name should default to object name when not provider in manifest")
						}
						return desired, nil
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"Success": {
			args: args{
				mg: kubernetesObject(),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return desired, nil
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SanitizeSecretsResolvesReferencesWithoutObserve": {
			reason: "Without an Observe in the same reconcile, the references should be resolved again, and a value read from a Secret should be applied but not stored in the Object.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						*obj.(*unstructured.Unstructured) = *referencedSecret()
						return nil
					}),
				},
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if diff := cmp.Diff(configMap(map[string]interface{}{"password": testSecretData}), desired); diff != "" {
							t.Errorf("SyncResource(...): -want desired, +got desired: %s", diff)
						}
						return desired, nil
					},
				},
			},
			want: want{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
				}),
			},
		},
		"SanitizeSecretsAppliesManifestResolvedByObserve": {
			reason: "The manifest that Observe resolved in the same reconcile should be applied without resolving the references again.",
			args: args{
				sanitizeSecrets:  true,
				resolvedManifest: []byte(fmt.Sprintf(`{"apiVersion":"v1","data":{"password":%q},"kind":"ConfigMap","metadata":{"name":"cm"}}`, testSecretData)),
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(errBoom),
				},
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if diff := cmp.Diff(configMap(map[string]interface{}{"password": testSecretData}), desired); diff != "" {
							t.Errorf("SyncResource(...): -want desired, +got desired: %s", diff)
						}
						return desired, nil
					},
				},
			},
			want: want{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
				}),
			},
		},
		"SanitizeSecretsScrubsErrors": {
			reason: "Values read from a Secret should be scrubbed from returned errors.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						*obj.(*unstructured.Unstructured) = *referencedSecret()
						return nil
					}),
				},
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return nil, errors.Errorf(`ConfigMap "cm" is invalid: data.password: Invalid value: %q (s3cr3t-value)`, testSecretData)
					},
				},
			},
			want: want{
				err: errors.New(`cannot create object: ConfigMap "cm" is invalid: data.password: Invalid value: "<redacted>" (<redacted>)`),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &external{
				logger:           logging.NewNopLogger(),
				syncer:           tc.args.syncer,
				localClient:      tc.args.client,
				sanitizeSecrets:  tc.args.sanitizeSecrets,
				resolvedManifest: tc.args.resolvedManifest,
			}
			got, gotErr := e.Create(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("e.Create(...): -want error, +got error: %s", diff)
			}

			if diff := cmp.Diff(tc.want.out, got); diff != "" {
				t.Fatalf("e.Create(...): -want out, +got out: %s", diff)
			}

			if tc.want.mg != nil {
				if diff := cmp.Diff(tc.want.mg, tc.args.mg, equateManifests()); diff != "" {
					t.Errorf("%s\ne.Create(...): -want managed resource, +got managed resource: %s", tc.reason, diff)
				}
			}
		})
	}
}

func TestUpdate(t *testing.T) {
	type args struct {
		mg               resource.Managed
		syncer           ResourceSyncer
		client           client.Client
		sanitizeSecrets  bool
		resolvedManifest []byte
	}
	type want struct {
		out managed.ExternalUpdate
		err error
		mg  resource.Managed
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"NotAValidManifest": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{"test": "not-a-valid-manifest"}`)
				}),
			},
			want: want{
				err: errors.Wrap(errors.Errorf(`Object 'Kind' is missing in '{"test": "not-a-valid-manifest"}'`), errUnmarshalTemplate),
			},
		},
		"FailedToApply": {
			args: args{
				mg: kubernetesObject(),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return nil, errBoom
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errApplyObject),
			},
		},
		"SuccessDefaultsToObjectName": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{
				    "apiVersion": "v1",
				    "kind": "Namespace" }`)
				}),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if desired.GetName() != testObjectName {
							t.Errorf("Name should default to object name when not provider in manifest")
						}
						return desired, nil
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"Success": {
			args: args{
				mg: kubernetesObject(),
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return desired, nil
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SanitizeSecretsResolvesReferencesWithoutObserve": {
			reason: "Without an Observe in the same reconcile, the references should be resolved again, and a value read from a Secret should be applied but not stored in the Object.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						*obj.(*unstructured.Unstructured) = *referencedSecret()
						return nil
					}),
				},
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						if diff := cmp.Diff(configMap(map[string]interface{}{"password": testSecretData}), desired); diff != "" {
							t.Errorf("SyncResource(...): -want desired, +got desired: %s", diff)
						}
						return desired, nil
					},
				},
			},
			want: want{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
					obj.Status.AtProvider.Manifest.Raw = []byte(`{"apiVersion":"v1","data":{"password":"<redacted>"},"kind":"ConfigMap","metadata":{"name":"cm"}}`)
				}),
			},
		},
		"SanitizeSecretsScrubsErrors": {
			reason: "Values read from a Secret should be scrubbed from returned errors.",
			args: args{
				sanitizeSecrets: true,
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapRaw
					obj.Spec.References = []objv1alpha1.Reference{secretReference("data.password")}
				}),
				client: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						*obj.(*unstructured.Unstructured) = *referencedSecret()
						return nil
					}),
				},
				syncer: &fake.ResourceSyncer{
					SyncResourceFn: func(ctx context.Context, obj *objv1alpha1.Object, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
						return nil, errors.Errorf(`ConfigMap "cm" is invalid: data.password: Invalid value: %q (s3cr3t-value)`, testSecretData)
					},
				},
			},
			want: want{
				err: errors.New(`cannot apply object: ConfigMap "cm" is invalid: data.password: Invalid value: "<redacted>" (<redacted>)`),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &external{
				logger:           logging.NewNopLogger(),
				syncer:           tc.args.syncer,
				localClient:      tc.args.client,
				sanitizeSecrets:  tc.args.sanitizeSecrets,
				resolvedManifest: tc.args.resolvedManifest,
			}
			got, gotErr := e.Update(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("e.Update(...): -want error, +got error: %s", diff)
			}

			if diff := cmp.Diff(tc.want.out, got); diff != "" {
				t.Fatalf("e.Update(...): -want out, +got out: %s", diff)
			}

			if tc.want.mg != nil {
				if diff := cmp.Diff(tc.want.mg, tc.args.mg, equateManifests()); diff != "" {
					t.Errorf("%s\ne.Update(...): -want managed resource, +got managed resource: %s", tc.reason, diff)
				}
			}
		})
	}
}

func TestDelete(t *testing.T) {
	type args struct {
		client resource.ClientApplicator
		mg     resource.Managed
	}
	type want struct {
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"NotAValidManifest": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{"test": "not-a-valid-manifest"}`)
				}),
			},
			want: want{
				err: errors.Wrap(errors.Errorf(`Object 'Kind' is missing in '{"test": "not-a-valid-manifest"}'`), errUnmarshalTemplate),
			},
		},
		"FailedToDelete": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: test.NewMockDeleteFn(errBoom),
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errDeleteObject),
			},
		},
		"SuccessDefaultsToObjectName": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = []byte(`{
				    "apiVersion": "v1",
				    "kind": "Namespace" }`)
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: test.NewMockDeleteFn(nil, func(obj client.Object) error {
							if obj.GetName() != testObjectName {
								t.Errorf("Name should default to object name when not provider in manifest")
							}
							return nil
						}),
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"Success": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: test.NewMockDeleteFn(nil),
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SuccessWithForegroundPropagation": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.DeletionPropagationPolicy = metav1.DeletePropagationForeground
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: func(_ context.Context, _ client.Object, opts ...client.DeleteOption) error {
							do := &client.DeleteOptions{}
							for _, o := range opts {
								o.ApplyToDelete(do)
							}
							if do.PropagationPolicy == nil || *do.PropagationPolicy != metav1.DeletePropagationForeground {
								t.Errorf("expected Foreground propagation policy, got %v", do.PropagationPolicy)
							}
							return nil
						},
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SuccessWithOrphanPropagation": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.DeletionPropagationPolicy = metav1.DeletePropagationOrphan
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: func(_ context.Context, _ client.Object, opts ...client.DeleteOption) error {
							do := &client.DeleteOptions{}
							for _, o := range opts {
								o.ApplyToDelete(do)
							}
							if do.PropagationPolicy == nil || *do.PropagationPolicy != metav1.DeletePropagationOrphan {
								t.Errorf("expected Orphan propagation policy, got %v", do.PropagationPolicy)
							}
							return nil
						},
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SuccessWithBackgroundPropagation": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.DeletionPropagationPolicy = metav1.DeletePropagationBackground
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockDelete: func(_ context.Context, _ client.Object, opts ...client.DeleteOption) error {
							do := &client.DeleteOptions{}
							for _, o := range opts {
								o.ApplyToDelete(do)
							}
							if do.PropagationPolicy == nil || *do.PropagationPolicy != metav1.DeletePropagationBackground {
								t.Errorf("expected Background propagation policy, got %v", do.PropagationPolicy)
							}
							return nil
						},
					},
				},
			},
			want: want{
				err: nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &external{
				logger: logging.NewNopLogger(),
				client: tc.args.client,
			}
			_, gotErr := e.Delete(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("e.Delete(...): -want error, +got error: %s", diff)
			}
		})
	}
}

func TestAddFinalizer(t *testing.T) {
	type args struct {
		client resource.ClientApplicator
		mg     resource.Managed
	}
	type want struct {
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err: errors.New(errNotKubernetesObject),
			},
		},
		"FailedToAddObjectFinalizer": {
			args: args{
				mg: kubernetesObject(),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockUpdate: test.NewMockUpdateFn(errBoom),
					},
				},
			},
			want: want{
				err: errors.Wrap(errBoom, errAddFinalizer),
			},
		},
		"ObjectFinalizerExists": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
				}),
			},
			want: want{
				err: nil,
			},
		},
		"NoReferenceObjectExists": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet:    test.NewMockGetFn(errBoom),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(errBoom,
						errGetReferencedResource), errAddFinalizer),
			},
		},
		"EmptyReference": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = []objv1alpha1.Reference{{}}
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"FailedToAddReferenceFinalizer": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *referenceObject()
							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil, func(obj client.Object) error {
							name := obj.GetName()
							if name == testReferenceObjectName {
								return errBoom
							}
							return nil
						}),
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(errBoom,
						errAddReferenceFinalizer), errAddFinalizer),
			},
		},
		"Success": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet:    test.NewMockGetFn(nil),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err: nil,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &objFinalizer{
				client: tc.args.client.Client,
			}
			gotErr := f.AddFinalizer(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("f.AddFinalizer(...): -want error, +got error: %s", diff)
			}
		})
	}
}

func TestRemoveFinalizer(t *testing.T) {
	type args struct {
		client resource.ClientApplicator
		mg     resource.Managed
	}
	type want struct {
		err        error
		finalizers []string
	}
	cases := map[string]struct {
		args
		want
	}{
		"NotKubernetesObject": {
			args: args{
				mg: notKubernetesObject{},
			},
			want: want{
				err:        errors.New(errNotKubernetesObject),
				finalizers: []string{},
			},
		},
		"FailedToRemoveObjectFinalizer": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockUpdate: test.NewMockUpdateFn(errBoom),
					},
				},
			},
			want: want{
				err:        errors.Wrap(errBoom, errRemoveFinalizer),
				finalizers: []string{},
			},
		},
		"NoObjectFinalizerExists": {
			args: args{
				mg: kubernetesObject(),
			},
			want: want{
				err:        nil,
				finalizers: nil,
			},
		},
		"NoReferenceFinalizerExists": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
					obj.Spec.References = objectReferences()
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *referenceObject()
							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err:        nil,
				finalizers: []string{},
			},
		},
		"ReferenceNotFound": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
					obj.Spec.References = objectReferences()
					obj.ObjectMeta.UID = someUID
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet:    test.NewMockGetFn(kerrors.NewNotFound(schema.GroupResource{}, testReferenceObjectName)),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err:        nil,
				finalizers: []string{},
			},
		},
		"FailedToRemoveReferenceFinalizer": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
					obj.Spec.References = objectReferences()
					obj.ObjectMeta.UID = someUID
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *referenceObjectWithFinalizer(refFinalizerNamePrefix + someUID)
							return nil
						},
						MockUpdate: test.NewMockUpdateFn(nil, func(obj client.Object) error {
							name := obj.GetName()
							if name == testReferenceObjectName {
								return errBoom
							}
							return nil
						}),
					},
				},
			},
			want: want{
				err: errors.Wrap(
					errors.Wrap(errBoom,
						errRemoveReferenceFinalizer), errRemoveFinalizer),
				finalizers: []string{objFinalizerName},
			},
		},
		"Success": {
			args: args{
				mg: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.ObjectMeta.Finalizers = append(obj.ObjectMeta.Finalizers, objFinalizerName)
					obj.Spec.References = objectReferences()
					obj.ObjectMeta.UID = someUID
				}),
				client: resource.ClientApplicator{
					Client: &test.MockClient{
						MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
							*obj.(*unstructured.Unstructured) = *referenceObjectWithFinalizer(refFinalizerNamePrefix + someUID)
							return nil
						}),
						MockUpdate: test.NewMockUpdateFn(nil),
					},
				},
			},
			want: want{
				err:        nil,
				finalizers: []string{},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &objFinalizer{
				client: tc.args.client.Client,
			}

			gotErr := f.RemoveFinalizer(context.Background(), tc.args.mg)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Errorf("f.RemoveFinalizer(...): -want error, +got error: %s", diff)
			}

			if _, ok := tc.args.mg.(*objv1alpha1.Object); ok {
				sort := cmpopts.SortSlices(func(a, b string) bool { return a < b })
				if diff := cmp.Diff(tc.want.finalizers, tc.args.mg.GetFinalizers(), sort); diff != "" {
					t.Errorf("managed resource finalizers: -want, +got: %s", diff)
				}
			}
		})
	}
}

func TestConnectionDetails(t *testing.T) {
	mockClient := func(secretData map[string]interface{}, err error) *test.MockClient {
		return &test.MockClient{
			MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
				if o, ok := obj.(*unstructured.Unstructured); o.GetKind() == "Secret" && ok && key.Name == testSecretName && key.Namespace == testNamespace {
					*obj.(*unstructured.Unstructured) = unstructured.Unstructured{
						Object: map[string]interface{}{
							"data": secretData,
						},
					}
				}
				return err
			},
		}
	}

	connDetail := objv1alpha1.ConnectionDetail{
		ObjectReference: corev1.ObjectReference{
			Kind:       "Secret",
			Namespace:  testNamespace,
			Name:       testSecretName,
			APIVersion: "v1",
			FieldPath:  "data.db-password",
		},
		ToConnectionSecretKey: "password",
	}

	type args struct {
		kube        client.Client
		connDetails []objv1alpha1.ConnectionDetail
	}
	type want struct {
		out managed.ConnectionDetails
		err error
	}
	cases := map[string]struct {
		args
		want
	}{
		"Fail_ObjectNotExisting": {
			args: args{
				kube: mockClient(
					map[string]interface{}{},
					kerrors.NewNotFound(schema.GroupResource{Group: "", Resource: "secrets"}, testSecretName),
				),
				connDetails: []objv1alpha1.ConnectionDetail{connDetail},
			},
			want: want{
				out: managed.ConnectionDetails{},
				err: errors.Wrap(kerrors.NewNotFound(schema.GroupResource{Group: "", Resource: "secrets"}, testSecretName), errGetObject),
			},
		},
		"Fail_FieldPathNotExisting": {
			args: args{
				kube: mockClient(
					map[string]interface{}{
						"non-db-password": "MTIzNDU=",
					},
					nil,
				),
				connDetails: []objv1alpha1.ConnectionDetail{connDetail},
			},
			want: want{
				out: managed.ConnectionDetails{},
				err: errors.Wrap(errors.Errorf("data.db-password: no such field"), errGetValueAtFieldPath),
			},
		},
		"Fail_InvalidEncoding": {
			args: args{
				kube: mockClient(
					map[string]interface{}{
						"db-password": "_messed_up_encoding",
					},
					nil,
				),
				connDetails: []objv1alpha1.ConnectionDetail{connDetail},
			},
			want: want{
				out: managed.ConnectionDetails{},
				err: errors.Wrap(base64.CorruptInputError(0), errDecodeSecretData),
			},
		},
		"Success": {
			args: args{
				kube: mockClient(
					map[string]interface{}{
						"db-password": "MTIzNDU=",
					},
					nil,
				),
				connDetails: []objv1alpha1.ConnectionDetail{connDetail},
			},
			want: want{
				out: managed.ConnectionDetails{
					"password": []byte("12345"),
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, gotErr := connectionDetails(context.Background(), tc.args.kube, tc.args.connDetails)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("connectionDetails(...): -want error, +got error: %s", diff)
			}
			if diff := cmp.Diff(tc.want.out, got); diff != "" {
				t.Errorf("connectionDetails(...): -want result, +got result: %s", diff)
			}
		})
	}
}

func TestUpdateConditionFromObserved(t *testing.T) {
	type args struct {
		obj             *objv1alpha1.Object
		observed        *unstructured.Unstructured
		sanitizeSecrets bool
	}
	type want struct {
		err        error
		conditions []xpv2.Condition
		logged     []interface{}
	}
	cases := map[string]struct {
		reason string
		args
		want
	}{
		"NoopIfNoPolicyDefined": {
			args: args{
				obj: &objv1alpha1.Object{},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{},
					},
				},
			},
			want: want{
				err:        nil,
				conditions: nil,
			},
		},
		"NoopIfSuccessfulCreatePolicyDefined": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicySuccessfulCreate,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{},
					},
				},
			},
			want: want{
				err:        nil,
				conditions: nil,
			},
		},
		"UnavailableIfDeriveFromObjectAndNotReady": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionFalse,
								},
							},
						},
					},
				},
			},
			want: want{
				err: nil,
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"UnavailableIfDerivedFromObjectAndNoCondition": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{},
					},
				},
			},
			want: want{
				err: nil,
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"AvailableIfDeriveFromObjectAndReady": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				},
			},
			want: want{
				err: nil,
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionTrue,
						Reason: xpv2.ReasonAvailable,
					},
				},
			},
		},
		"UnavailableIfDerivedFromObjectAndCantParse": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": "not a conditioned status",
					},
				},
			},
			want: want{
				err: nil,
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"UnavailableIfAllTrueWithoutConditions": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyAllTrue,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"UnavailableIfAllTrueAndCantParse": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyAllTrue,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": "not a conditioned status",
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"UnavailableIfAllTrueAndAnyConditionFalse": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyAllTrue,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "condition1",
									Status: corev1.ConditionFalse,
								},
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"AvailableIfAllTrueAndAllConditionsTrue": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyAllTrue,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "condition1",
									Status: corev1.ConditionTrue,
								},
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionTrue,
						Reason: xpv2.ReasonAvailable,
					},
				},
			},
		},
		"AvailableIfCelAllMacroTrue": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.status.conditions.all(x, x.status == "True")`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "condition1",
									Status: corev1.ConditionTrue,
								},
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionTrue,
						Reason: xpv2.ReasonAvailable,
					},
				},
			},
		},
		"UnavailableIfCelAllMacroFalse": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.status.conditions.all(x, x.status == "True")`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "condition1",
									Status: corev1.ConditionTrue,
								},
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionFalse,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"AvailableIfCelCustomField": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.status.isReady == true`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": map[string]any{
							"isReady": true,
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionTrue,
						Reason: xpv2.ReasonAvailable,
					},
				},
			},
		},
		"UnavailableIfCelCustomFieldNotThere": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.status.isReady == true`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": map[string]any{},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:    xpv2.TypeReady,
						Status:  corev1.ConditionFalse,
						Reason:  xpv2.ReasonUnavailable,
						Message: fmt.Sprintf("%s: %s", errCelQueryFailedToEvalProgram, "no such key: isReady"),
					},
				},
			},
		},
		"AvailableIfCelQueryUsesOptionalFieldSelection": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.?status.?conditions.orValue([]).exists(c, c.type == "Complete" && c.status == "True")`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "Complete",
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionTrue,
						Reason: xpv2.ReasonAvailable,
					},
				},
			},
		},
		"UnavailableIfCelQueryUsesOptionalFieldSelectionAndStatusNotThere": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.?status.?conditions.orValue([]).exists(c, c.type == "Complete" && c.status == "True")`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Status: corev1.ConditionFalse,
						Reason: xpv2.ReasonUnavailable,
					},
				},
			},
		},
		"AvailableIfCelQueryUsesExistsToAPath": {
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy:   objv1alpha1.ReadinessPolicyDeriveFromCelQuery,
							CelQuery: `object.status.conditions.exists(c, c.type == "condition1" && c.status == "True" )`,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"status": xpv2.ConditionedStatus{
							Conditions: []xpv2.Condition{
								{
									Type:   "condition1",
									Status: corev1.ConditionTrue,
								},
								{
									Type:   xpv2.TypeReady,
									Status: corev1.ConditionFalse,
								},
							},
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{
					{
						Type:   xpv2.TypeReady,
						Reason: xpv2.ReasonAvailable,
						Status: corev1.ConditionTrue,
					},
				},
			},
		},
		"RedactsLoggedSecretData": {
			reason: "The data of an observed Secret should be redacted from debug logs, also without secret sanitization.",
			args: args{
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "v1",
						"kind":       "Secret",
						"data": map[string]interface{}{
							"password": testSecretData,
						},
					},
				},
			},
			want: want{
				conditions: []xpv2.Condition{xpv2.Unavailable()},
				logged: []interface{}{
					&unstructured.Unstructured{
						Object: map[string]interface{}{
							"apiVersion": "v1",
							"kind":       "Secret",
							"data":       map[string]interface{}{"redacted": nil},
						},
					},
				},
			},
		},
		"RedactsLoggedSecretSourcedValues": {
			reason: "Values patched from a Secret should be redacted from debug logs of the observed object.",
			args: args{
				sanitizeSecrets: true,
				obj: &objv1alpha1.Object{
					Spec: objv1alpha1.ObjectSpec{
						References: []objv1alpha1.Reference{secretReference("data.password")},
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyAllTrue,
						},
					},
				},
				observed: configMap(map[string]interface{}{"password": testSecretData}),
			},
			want: want{
				conditions: []xpv2.Condition{xpv2.Unavailable()},
				logged: []interface{}{
					configMap(map[string]interface{}{"password": "<redacted>"}),
				},
			},
		},
		"LogsOnlyIdentityIfObjectWasDeleted": {
			reason: "While the Object is being deleted, the values read from a Secret are unknown, so only the identity of the observed object should be logged.",
			args: args{
				sanitizeSecrets: true,
				obj: &objv1alpha1.Object{
					ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: ptr.To(metav1.Now())},
					Spec: objv1alpha1.ObjectSpec{
						References: []objv1alpha1.Reference{secretReference("data.password")},
						Readiness: objv1alpha1.Readiness{
							Policy: objv1alpha1.ReadinessPolicyDeriveFromObject,
						},
					},
				},
				observed: configMap(map[string]interface{}{"copy": testSecretData}),
			},
			want: want{
				conditions: []xpv2.Condition{xpv2.Unavailable()},
				logged: []interface{}{
					map[string]string{"apiVersion": "v1", "kind": "ConfigMap", "namespace": "", "name": "cm"},
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := &observedLogger{Logger: logging.NewNopLogger()}
			e := &external{
				logger:          l,
				sanitizeSecrets: tc.args.sanitizeSecrets,
			}
			gotErr := e.updateConditionFromObserved(tc.args.obj, tc.args.observed)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("updateConditionFromObserved(...): -want error, +got error: %s", diff)
			}
			if diff := cmp.Diff(tc.want.conditions, tc.args.obj.Status.Conditions, cmpopts.SortSlices(func(a, b xpv2.Condition) bool {
				return a.Type < b.Type
			}), cmpopts.IgnoreFields(xpv2.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("updateConditionFromObserved(...): -want result, +got result: %s", diff)
			}
			if tc.want.logged != nil {
				got := make([]interface{}, 0, len(l.observed))
				for _, o := range l.observed {
					if m, ok := o.(logr.Marshaler); ok {
						o = m.MarshalLog()
					}
					got = append(got, o)
				}
				if diff := cmp.Diff(tc.want.logged, got); diff != "" {
					t.Errorf("%s\nupdateConditionFromObserved(...): -want logged, +got logged: %s", tc.reason, diff)
				}
			}
		})
	}
}

func TestSetAtProviderRemovesManagedFields(t *testing.T) {
	type args struct {
		obj      *objv1alpha1.Object
		observed *unstructured.Unstructured
	}
	type want struct {
		err              error
		hasManagedFields bool
	}
	cases := map[string]struct {
		removeManagedFields bool
		args
		want
	}{
		"ManagedFieldsAreRemovedWhenEnabled": {
			removeManagedFields: true,
			args: args{
				obj: kubernetesObject(),
				observed: externalResource(func(res *unstructured.Unstructured) {
					res.SetManagedFields([]metav1.ManagedFieldsEntry{
						{
							Manager:   "some-manager",
							Operation: metav1.ManagedFieldsOperationUpdate,
						},
					})
				}),
			},
			want: want{
				hasManagedFields: false,
			},
		},
		"ManagedFieldsPreservedWhenDisabled": {
			removeManagedFields: false,
			args: args{
				obj: kubernetesObject(),
				observed: externalResource(func(res *unstructured.Unstructured) {
					res.SetManagedFields([]metav1.ManagedFieldsEntry{
						{
							Manager:   "some-manager",
							Operation: metav1.ManagedFieldsOperationUpdate,
						},
					})
				}),
			},
			want: want{
				hasManagedFields: true,
			},
		},
		"NoManagedFieldsStillWorks": {
			removeManagedFields: true,
			args: args{
				obj:      kubernetesObject(),
				observed: externalResource(),
			},
			want: want{
				hasManagedFields: false,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &external{
				logger:              logging.NewNopLogger(),
				removeManagedFields: tc.removeManagedFields,
			}
			gotErr := e.setAtProvider(tc.args.obj, tc.args.observed)
			if diff := cmp.Diff(tc.want.err, gotErr, test.EquateErrors()); diff != "" {
				t.Fatalf("setAtProvider(...): -want error, +got error: %s", diff)
			}
			// Unmarshal the manifest written to status and check for managedFields
			var manifest unstructured.Unstructured
			if err := json.Unmarshal(tc.args.obj.Status.AtProvider.Manifest.Raw, &manifest); err != nil {
				t.Fatalf("failed to unmarshal manifest from status: %v", err)
			}
			gotManagedFields := manifest.GetManagedFields()
			if tc.want.hasManagedFields && len(gotManagedFields) == 0 {
				t.Errorf("expected managedFields but got none")
			}
			if !tc.want.hasManagedFields && len(gotManagedFields) > 0 {
				t.Errorf("expected no managedFields but got: %v", gotManagedFields)
			}
		})
	}
}

func TestLoggableRedactsSecretData(t *testing.T) {
	secretManifest := []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"creds"},"data":{"password":"c2VjcmV0"},"stringData":{"user":"admin"}}`)
	redactedManifest := []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"creds"},"data":{"redacted":null},"stringData":{"redacted":null}}`)
	secretWithoutData := []byte(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"creds"}}`)
	configMapManifest := []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"},"data":{"key":"value"}}`)
	invalidManifest := []byte(`{not json`)

	normalize := func(raw []byte) interface{} {
		var v interface{}
		if err := json.Unmarshal(raw, &v); err != nil {
			return string(raw)
		}
		return v
	}

	type args struct {
		obj *objv1alpha1.Object
	}
	type want struct {
		spec   []byte
		status []byte
	}
	cases := map[string]struct {
		args args
		want want
	}{
		"SecretDataAndStringDataRedacted": {
			args: args{
				obj: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = secretManifest
					obj.Status.AtProvider.Manifest.Raw = secretManifest
				}),
			},
			want: want{
				spec:   redactedManifest,
				status: redactedManifest,
			},
		},
		"SecretWithoutDataUntouched": {
			args: args{
				obj: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = secretWithoutData
				}),
			},
			want: want{
				spec: secretWithoutData,
			},
		},
		"NonSecretManifestUntouched": {
			args: args{
				obj: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = configMapManifest
				}),
			},
			want: want{
				spec: configMapManifest,
			},
		},
		"UnparseableManifestUntouched": {
			args: args{
				obj: kubernetesObject(func(obj *objv1alpha1.Object) {
					obj.Spec.ForProvider.Manifest.Raw = invalidManifest
				}),
			},
			want: want{
				spec: invalidManifest,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			specBefore := string(tc.args.obj.Spec.ForProvider.Manifest.Raw)

			got, ok := loggable(tc.args.obj).MarshalLog().(*objv1alpha1.Object)
			if !ok {
				t.Fatalf("MarshalLog() did not return an Object")
			}

			if diff := cmp.Diff(normalize(tc.want.spec), normalize(got.Spec.ForProvider.Manifest.Raw)); diff != "" {
				t.Errorf("spec manifest: -want +got\n%s", diff)
			}
			if diff := cmp.Diff(normalize(tc.want.status), normalize(got.Status.AtProvider.Manifest.Raw)); diff != "" {
				t.Errorf("status manifest: -want +got\n%s", diff)
			}
			if diff := cmp.Diff(specBefore, string(tc.args.obj.Spec.ForProvider.Manifest.Raw)); diff != "" {
				t.Errorf("original Object was mutated: -want +got\n%s", diff)
			}
		})
	}
}
