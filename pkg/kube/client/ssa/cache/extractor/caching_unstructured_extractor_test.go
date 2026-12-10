package extractor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/handler3"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"github.com/crossplane/crossplane-runtime/v2/pkg/test"

	_ "embed"
)

//go:embed test/k8s_objects_for_extraction/1_for_extraction.json
var testObjectForExtraction1 []byte

//go:embed test/k8s_objects_for_extraction/1_extracted.json
var wantExtracted1 []byte

//go:embed test/k8s_objects_for_extraction/2_for_extraction.json
var testObjectForExtraction2 []byte

//go:embed test/k8s_objects_for_extraction/2_extracted.json
var wantExtracted2 []byte

//go:embed test/k8s_objects_for_extraction/3_for_extraction.json
var testObjectForExtraction3 []byte

//go:embed test/k8s_objects_for_extraction/3_extracted.json
var wantExtracted3 []byte

type args struct {
	objectToExtract []byte
	fieldManager    string
}
type want struct {
	extractedObject []byte
	wantErr         error
}

func fakeAPIServerBroken(fixtureFilePath string) (*httptest.Server, error) {
	content, err := os.ReadFile("test/openapi_schemas/ref_validation_test/" + fixtureFilePath)
	if err != nil {
		return nil, err
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/openapi/v3/apis/nop.example.org/v1alpha1" && r.URL.Query().Get("hash") == "014fbff9a07c":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write(content)
		case r.URL.Path == "/openapi/v3":
			// return root content
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"paths":{"apis/nop.example.org/v1alpha1":{"serverRelativeURL":"/openapi/v3/apis/nop.example.org/v1alpha1?hash=014fbff9a07c"}}} `))
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}))
	return server, nil
}

func mockServeOAPISchema(path string, w http.ResponseWriter) {
	responses := map[string]string{
		"/openapi/v3/apis/apps/v1":                    "apps.v1.json",
		"/openapi/v3/api/v1":                          "core.v1.json",
		"/openapi/v3/apis/pkg.crossplane.io/v1alpha1": "pkg.crossplane.io.v1alpha1.json",
		"/openapi/v3/apis/pkg.crossplane.io/v1beta1":  "pkg.crossplane.io.v1beta1.json",
		"/openapi/v3/apis/pkg.crossplane.io/v1":       "pkg.crossplane.io.v1.json",
		"/openapi/v3/apis/nop.example.org/v1alpha1":   "nop.example.org.v1alpha1.json",
		"/openapi/v3/apis/security.openshift.io/v1":   "security.openshift.io.v1.json",
	}
	respFile, ok := responses[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	file, err := os.Open("test/openapi_schemas/" + respFile)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	io.Copy(w, file)
}

type mockAPIServer struct {
	server        *httptest.Server
	discoveryData handler3.OpenAPIV3Discovery
	rootPrefix    string

	mu             sync.Mutex
	requestedPaths []string
}

func (mas *mockAPIServer) recordRequestPath(path string) {
	mas.mu.Lock()
	defer mas.mu.Unlock()
	mas.requestedPaths = append(mas.requestedPaths, path)
}

func (mas *mockAPIServer) requestPaths() []string {
	mas.mu.Lock()
	defer mas.mu.Unlock()
	return append([]string(nil), mas.requestedPaths...)
}

var discoveryDataInitial = map[string]string{
	"api/v1":                          "111",
	"apis/apps/v1":                    "111",
	"apis/pkg.crossplane.io/v1alpha1": "111",
	"apis/pkg.crossplane.io/v1beta1":  "111",
	"apis/pkg.crossplane.io/v1":       "",
	"apis/nop.example.org/v1alpha1":   "111",
	"apis/security.openshift.io/v1":   "111",
}

var discoveryDataChangedRemoval = map[string]string{
	"api/v1":                        "111",
	"apis/apps/v1":                  "111",
	"apis/pkg.crossplane.io/v1":     "",
	"apis/nop.example.org/v1alpha1": "222",
}

func newMockAPIServer() (*mockAPIServer, error) {
	return newMockAPIServerWithRootPrefix("")
}

// newMockAPIServerWithRootPrefix returns a mock API server that serves the
// OpenAPI v3 discovery endpoint under the given root path prefix, mimicking a
// cluster whose API is exposed behind e.g. "/k8s". An empty prefix produces the
// default "served at the root" behaviour.
func newMockAPIServerWithRootPrefix(rootPrefix string) (*mockAPIServer, error) {
	as := &mockAPIServer{rootPrefix: rootPrefix}

	as.setDiscoveryData(discoveryDataInitial)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		as.recordRequestPath(r.URL.Path)
		path := strings.TrimPrefix(r.URL.Path, rootPrefix)
		switch {
		case strings.HasPrefix(path, "/openapi/v3/api"):
			mockServeOAPISchema(path, w)

		case path == "/openapi/v3":
			// return root content
			content, err := json.Marshal(as.discoveryData)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write(content)
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}))
	as.server = server
	return as, nil
}

func (mas *mockAPIServer) setDiscoveryData(pathToHash map[string]string) {
	disco := handler3.OpenAPIV3Discovery{
		Paths: map[string]handler3.OpenAPIV3DiscoveryGroupVersion{},
	}
	for path, hash := range pathToHash {
		hashParamStr := ""
		if hash != "" {
			hashParamStr = "?hash=" + hash
		}
		disco.Paths[path] = handler3.OpenAPIV3DiscoveryGroupVersion{
			ServerRelativeURL: mas.rootPrefix + "/openapi/v3/" + path + hashParamStr,
		}
	}
	mas.discoveryData = disco
}

func TestExtract(t *testing.T) {
	tests := []struct {
		args args
		want want
		name string
	}{
		{
			name: "SuccessfulExtract",
			args: args{
				objectToExtract: testObjectForExtraction1,
				fieldManager:    "dude",
			},
			want: want{
				extractedObject: wantExtracted1,
			},
		},
		{
			name: "SuccessfulExtractWithFieldManagerOwnsNothing",
			args: args{
				objectToExtract: testObjectForExtraction2,
				fieldManager:    "another-guy",
			},
			want: want{
				extractedObject: wantExtracted2,
			},
		},
		{
			name: "SuccessfulExtractWithDefaulting",
			args: args{
				objectToExtract: testObjectForExtraction3,
				fieldManager:    "provider-kubernetes/sample-deployment-owner",
			},
			want: want{
				extractedObject: wantExtracted3,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockK8sAPIServer, err := newMockAPIServer()
			if err != nil {
				t.Fatalf("cannot initialize mock API server: %v", err)
			}
			rc := &rest.Config{
				Host: mockK8sAPIServer.server.URL,
				ContentConfig: rest.ContentConfig{
					NegotiatedSerializer: scheme.Codecs,
					GroupVersion:         &appsv1.SchemeGroupVersion,
				},
			}
			dc, err := discovery.NewDiscoveryClientForConfig(rc)
			if err != nil {
				t.Fatal(err)
			}

			cache := &GVKParserCache{
				store: map[schema.GroupVersion]*gvkParserCacheEntry{},
			}
			ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
			if err != nil {
				t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
			}

			obj := map[string]interface{}{}
			if err := json.Unmarshal(tt.args.objectToExtract, &obj); err != nil {
				t.Fatalf("an error '%s' was not expected", err)
			}
			u := &unstructured.Unstructured{Object: obj}
			extracted, err := ext.Extract(u, tt.args.fieldManager)
			if err != nil {
				t.Fatal(err)
			}

			wantUnstructured := &unstructured.Unstructured{}
			if errU := wantUnstructured.UnmarshalJSON(tt.want.extractedObject); errU != nil {
				t.Fatal(errU)
			}

			if diff := cmp.Diff(tt.want.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("expected err: -want +got\n%s", diff)
			}
			if diff := cmp.Diff(wantUnstructured.Object, extracted.Object); diff != "" {
				t.Fatalf("-want +got\n%s", diff)
			}
		})
	}
}

type discoveryTestWant struct {
	apiPaths []string
	err      error
}

func TestDiscovery(t *testing.T) {
	commonWantPaths := []string{
		"apis/apps/v1",
		"api/v1",
		"apis/pkg.crossplane.io/v1",
		"apis/nop.example.org/v1alpha1",
	}
	tests := []struct {
		want       discoveryTestWant
		name       string
		rootPrefix string
	}{
		{
			// Default case: API server exposed at the root, so
			// ServerRelativeURL values start at "/openapi/v3/...".
			name: "Discovery",
			want: discoveryTestWant{
				apiPaths: commonWantPaths,
			},
		},
		{
			// Regression coverage: API server exposed behind a URL path
			// prefix (e.g. an API proxy at "/k8s"), so ServerRelativeURL
			// values are prefixed. discoveryPaths must strip that prefix
			// before matching against "/openapi/v3", otherwise it fails to
			// identify these as OpenAPI v3 URLs.
			name:       "DiscoveryWithRootPathPrefix",
			rootPrefix: "/k8s",
			want: discoveryTestWant{
				apiPaths: commonWantPaths,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockK8sAPIServer, err := newMockAPIServerWithRootPrefix(tt.rootPrefix)
			if err != nil {
				t.Fatalf("cannot initialize mock API server: %v", err)
			}
			rc := &rest.Config{
				Host: mockK8sAPIServer.server.URL + tt.rootPrefix,
				ContentConfig: rest.ContentConfig{
					NegotiatedSerializer: scheme.Codecs,
					GroupVersion:         &appsv1.SchemeGroupVersion,
				},
			}
			dc, err := discovery.NewDiscoveryClientForConfig(rc)
			if err != nil {
				t.Fatal(err)
			}

			ctx := t.Context()
			paths, etags, err := discoveryPaths(ctx, dc.RESTClient())
			if diff := cmp.Diff(tt.want.err, err, test.EquateErrors()); diff != "" {
				t.Fatalf("discovery error (-want +got):\n%s", diff)
			}

			for _, wp := range tt.want.apiPaths {
				oapiGV, ok := paths[wp]
				if !ok {
					t.Fatalf("wanted path %s not found in discovery", wp)
				}
				if _, ok := etags[wp]; !ok {
					t.Fatalf("wanted path %s not found in discovery", wp)
				}

				// Round-trip the schema fetch through the returned
				// OpenAPIGroupVersion. This exercises the whole flow -
				// discovery, URL normalization and schema retrieval -
				// against the mock server for both the default and
				// prefixed cases.
				if _, err := newParserFromOpenAPIGroupVersion(ctx, oapiGV); err != nil {
					t.Fatalf("unexpected error building parser for %s (rootPrefix=%q): %v", wp, tt.rootPrefix, err)
				}
			}

			// Every request that hit the mock server (discovery + each
			// per-GV schema fetch) must arrive with the configured
			// rootPrefix intact, i.e. the client rebuilt the full URL
			// correctly from the normalized ServerRelativeURL and never
			// dropped or double-stamped the prefix.
			wantPathPrefix := tt.rootPrefix + "/openapi/v3"
			for _, got := range mockK8sAPIServer.requestPaths() {
				if !strings.HasPrefix(got, wantPathPrefix) {
					t.Fatalf("request %q did not start with expected prefix %q (rootPrefix=%q)", got, wantPathPrefix, tt.rootPrefix)
				}
			}
		})
	}
}

func TestStripAPIRootPrefix(t *testing.T) {
	tests := []struct {
		name                string
		input               handler3.OpenAPIV3DiscoveryGroupVersion
		rootPrefix          string
		wantURL             string
		wantUseClientPrefix bool
	}{
		{
			name:                "NoPrefix",
			input:               handler3.OpenAPIV3DiscoveryGroupVersion{ServerRelativeURL: "/openapi/v3/apis/apps/v1?hash=111"},
			rootPrefix:          "",
			wantURL:             "/openapi/v3/apis/apps/v1?hash=111",
			wantUseClientPrefix: true,
		},
		{
			// Regression coverage: an API server exposed behind a URL
			// path prefix returns ServerRelativeURL values that include
			// the prefix. stripAPIRootPrefix must remove that prefix so
			// the "/openapi/v3" check matches and the client uses AbsPath
			// (which prepends its own base path) rather than issuing the
			// raw, already-prefixed URL directly.
			name:                "WithPrefix",
			input:               handler3.OpenAPIV3DiscoveryGroupVersion{ServerRelativeURL: "/k8s/openapi/v3/apis/apps/v1?hash=111"},
			rootPrefix:          "/k8s",
			wantURL:             "/openapi/v3/apis/apps/v1?hash=111",
			wantUseClientPrefix: true,
		},
		{
			// Safety: an entry that legitimately does not start with
			// /openapi/v3 (either because the server returned an
			// absolute-looking URL or because our rootPrefix guess was
			// wrong) must not be flagged for AbsPath-style URL rebuilding.
			name:                "NoOpenAPIv3Prefix",
			input:               handler3.OpenAPIV3DiscoveryGroupVersion{ServerRelativeURL: "/some/other/path"},
			rootPrefix:          "",
			wantURL:             "/some/other/path",
			wantUseClientPrefix: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotGV, gotUseClientPrefix := stripAPIRootPrefix(tt.input, tt.rootPrefix)
			if gotGV.ServerRelativeURL != tt.wantURL {
				t.Errorf("ServerRelativeURL = %q, want %q", gotGV.ServerRelativeURL, tt.wantURL)
			}
			if gotUseClientPrefix != tt.wantUseClientPrefix {
				t.Errorf("useClientPrefix = %v, want %v", gotUseClientPrefix, tt.wantUseClientPrefix)
			}
		})
	}
}

type newParserTestArgs struct {
	gvpath string
}
type newParserTestWant struct {
	gvks []schema.GroupVersionKind
}

func TestNewParser(t *testing.T) {
	tests := []struct {
		args newParserTestArgs
		want newParserTestWant
		name string
	}{
		{
			name: "apps/v1",
			args: newParserTestArgs{
				gvpath: "apis/apps/v1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "apps", Version: "v1", Kind: "Deployment"},
					{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
					{Group: "apps", Version: "v1", Kind: "StatefulSet"},
					{Group: "apps", Version: "v1", Kind: "DaemonSet"},
					{Group: "apps", Version: "v1", Kind: "ControllerRevision"},
				},
			},
		},
		{
			name: "pkg.crossplane.io/v1beta1",
			args: newParserTestArgs{
				gvpath: "apis/pkg.crossplane.io/v1beta1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "pkg.crossplane.io", Version: "v1beta1", Kind: "DeploymentRuntimeConfig"},
					{Group: "pkg.crossplane.io", Version: "v1beta1", Kind: "FunctionRevision"},
					{Group: "pkg.crossplane.io", Version: "v1beta1", Kind: "Function"},
					{Group: "pkg.crossplane.io", Version: "v1beta1", Kind: "Lock"},
				},
			},
		},
		{
			name: "apis/pkg.crossplane.io/v1alpha1",
			args: newParserTestArgs{
				gvpath: "apis/pkg.crossplane.io/v1alpha1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "pkg.crossplane.io", Version: "v1alpha1", Kind: "ControllerConfig"},
				},
			},
		},
		{
			name: "apis/pkg.crossplane.io/v1",
			args: newParserTestArgs{
				gvpath: "apis/pkg.crossplane.io/v1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "pkg.crossplane.io", Version: "v1", Kind: "ConfigurationRevision"},
					{Group: "pkg.crossplane.io", Version: "v1", Kind: "Configuration"},
					{Group: "pkg.crossplane.io", Version: "v1", Kind: "ProviderRevision"},
					{Group: "pkg.crossplane.io", Version: "v1", Kind: "Provider"},
				},
			},
		},
		{
			name: "nopresources",
			args: newParserTestArgs{
				gvpath: "apis/nop.example.org/v1alpha1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "nop.example.org", Version: "v1alpha1", Kind: "NopResource"},
					{Group: "nop.example.org", Version: "v1alpha1", Kind: "XNopResource"},
				},
			},
		},
		{
			// OpenShift declares SecurityContextConstraints twice in this
			// group version, see TestNewParserDuplicateGVK.
			name: "security.openshift.io/v1",
			args: newParserTestArgs{
				gvpath: "apis/security.openshift.io/v1",
			},
			want: newParserTestWant{
				gvks: []schema.GroupVersionKind{
					{Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints"},
					{Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraintsList"},
					{Group: "security.openshift.io", Version: "v1", Kind: "RangeAllocation"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockK8sAPIServer, err := newMockAPIServer()
			if err != nil {
				t.Fatalf("cannot initialize mock API server: %v", err)
			}
			rc := &rest.Config{
				Host: mockK8sAPIServer.server.URL,
				ContentConfig: rest.ContentConfig{
					NegotiatedSerializer: scheme.Codecs,
					GroupVersion:         &appsv1.SchemeGroupVersion,
				},
			}
			dc, err := discovery.NewDiscoveryClientForConfig(rc)
			if err != nil {
				t.Fatal(err)
			}

			paths, _, err := discoveryPaths(context.TODO(), dc.RESTClient())
			if err != nil {
				t.Fatalf("cannot get discovery paths: %v", err)
			}
			la, ok := paths[tt.args.gvpath]
			if !ok {
				t.Fatalf("wanted path %s not found in discovery", tt.args.gvpath)
			}
			parser, err := newParserFromOpenAPIGroupVersion(context.TODO(), la)
			if err != nil {
				t.Fatalf("unexpected error when creating parser: %v", err)
			}
			for _, gvk := range tt.want.gvks {
				ps := parser.Type(gvk)
				if ps == nil {
					t.Fatalf("expected parser to have gvk %s, it does not exist", gvk)
				}
				if !ps.IsValid() {
					t.Fatalf("expected parser to return a valid parsable type for gvk %s", gvk)
				}
			}
		})
	}
}

func gvkSchema(gvk schema.GroupVersionKind) *spec.Schema {
	s := &spec.Schema{}
	s.Type = spec.StringOrArray{"object"}
	s.AddExtension(groupVersionKindExtensionKey, []interface{}{
		map[string]interface{}{"group": gvk.Group, "version": gvk.Version, "kind": gvk.Kind},
	})
	return s
}

func TestNewParserDuplicateGVK(t *testing.T) {
	widget := schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Widget"}
	gadget := schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Gadget"}
	specs := map[string]*spec.Schema{
		"org.example.v1.Widget":        gvkSchema(widget),
		"com.example.legacy.v1.Widget": gvkSchema(widget),
		"org.example.v1.Gadget":        gvkSchema(gadget),
	}
	errAmbiguous := "ambiguous schemas for example.org/v1, Kind=Widget: com.example.legacy.v1.Widget, org.example.v1.Widget"

	tests := map[string]struct {
		pathReferenced map[string]bool
		wantSchema     string
		wantErr        string
	}{
		"OneReferencedCandidateIsUsed": {
			pathReferenced: map[string]bool{"org.example.v1.Widget": true},
			wantSchema:     "org.example.v1.Widget",
		},
		"NoReferencedCandidateIsAmbiguous": {
			wantErr: errAmbiguous,
		},
		"TwoReferencedCandidatesAreAmbiguous": {
			pathReferenced: map[string]bool{"org.example.v1.Widget": true, "com.example.legacy.v1.Widget": true},
			wantErr:        errAmbiguous,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			parser, err := newGVKParser(specs, false, tc.pathReferenced)
			if err != nil {
				t.Fatalf("unexpected error when creating parser: %v", err)
			}

			typ, err := parser.TypeOrError(widget)
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
			}
			if diff := cmp.Diff(tc.wantErr, gotErr); diff != "" {
				t.Fatalf("TypeOrError(%s) error: -want +got\n%s", widget, diff)
			}
			if diff := cmp.Diff(tc.wantSchema, parser.gvks[widget]); diff != "" {
				t.Fatalf("schema for %s: -want +got\n%s", widget, diff)
			}
			if (typ == nil) != (tc.wantSchema == "") {
				t.Fatalf("TypeOrError(%s) type: got %v, want schema %q", widget, typ, tc.wantSchema)
			}
			if parser.Type(widget) == nil && tc.wantSchema != "" {
				t.Fatalf("Type(%s) returned nil, want schema %q", widget, tc.wantSchema)
			}

			if _, err := parser.TypeOrError(gadget); err != nil {
				t.Fatalf("TypeOrError(%s) for a non-duplicated kind: unexpected error: %v", gadget, err)
			}
		})
	}

	t.Run("UnknownKind", func(t *testing.T) {
		parser, err := newGVKParser(specs, false, nil)
		if err != nil {
			t.Fatalf("unexpected error when creating parser: %v", err)
		}
		unknown := schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Unknown"}
		_, err = parser.TypeOrError(unknown)
		if diff := cmp.Diff("no schema for example.org/v1, Kind=Unknown", fmt.Sprint(err)); diff != "" {
			t.Fatalf("-want +got\n%s", diff)
		}
	})
}

func TestExtractAmbiguousGVK(t *testing.T) {
	mockK8sAPIServer, err := newMockAPIServer()
	if err != nil {
		t.Fatalf("cannot initialize mock API server: %v", err)
	}
	rc := &rest.Config{
		Host: mockK8sAPIServer.server.URL,
		ContentConfig: rest.ContentConfig{
			NegotiatedSerializer: scheme.Codecs,
			GroupVersion:         &appsv1.SchemeGroupVersion,
		},
	}
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}

	widget := nopExampleV1alpha1GroupVersion.WithKind("Widget")
	parser, err := newGVKParser(map[string]*spec.Schema{
		"a.Widget": gvkSchema(widget),
		"b.Widget": gvkSchema(widget),
	}, false, nil)
	if err != nil {
		t.Fatalf("unexpected error when creating parser: %v", err)
	}
	// Seed the cache with the discovery ETag so the ambiguous parser is used.
	cache := &GVKParserCache{
		store: map[schema.GroupVersion]*gvkParserCacheEntry{
			nopExampleV1alpha1GroupVersion: {parser: parser, etag: discoveryDataInitial["apis/nop.example.org/v1alpha1"]},
		},
	}
	ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
	if err != nil {
		t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(widget)
	u.SetName("test")
	_, err = ext.Extract(u, "provider-kubernetes/test")
	want := "ambiguous schemas for nop.example.org/v1alpha1, Kind=Widget: a.Widget, b.Widget"
	if diff := cmp.Diff(want, fmt.Sprint(err)); diff != "" {
		t.Fatalf("-want +got\n%s", diff)
	}
}

func TestExtractOpenShiftSecurityContextConstraints(t *testing.T) {
	mockK8sAPIServer, err := newMockAPIServer()
	if err != nil {
		t.Fatalf("cannot initialize mock API server: %v", err)
	}
	rc := &rest.Config{
		Host: mockK8sAPIServer.server.URL,
		ContentConfig: rest.ContentConfig{
			NegotiatedSerializer: scheme.Codecs,
			GroupVersion:         &appsv1.SchemeGroupVersion,
		},
	}
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	cache := &GVKParserCache{
		store: map[schema.GroupVersion]*gvkParserCacheEntry{},
	}
	ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
	if err != nil {
		t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
	}

	sccGVK := schema.GroupVersionKind{Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints"}
	parser, err := ext.(*cachingUnstructuredExtractor).getParserForGV(context.TODO(), sccGVK.GroupVersion())
	if err != nil {
		t.Fatalf("unexpected error when getting parser: %v", err)
	}
	if diff := cmp.Diff("io.openshift.security.v1.SecurityContextConstraints", parser.gvks[sccGVK]); diff != "" {
		t.Fatalf("schema for %s: -want +got\n%s", sccGVK, diff)
	}

	// userNamespaceLevel only exists in the io.openshift schema that the
	// API paths reference, not in the legacy com.github.openshift one.
	u := &unstructured.Unstructured{}
	if err := u.UnmarshalJSON([]byte(`{
		"apiVersion": "security.openshift.io/v1",
		"kind": "SecurityContextConstraints",
		"metadata": {
			"name": "test-scc",
			"managedFields": [{
				"apiVersion": "security.openshift.io/v1",
				"fieldsType": "FieldsV1",
				"fieldsV1": {"f:allowHostIPC": {}, "f:userNamespaceLevel": {}},
				"manager": "provider-kubernetes/test",
				"operation": "Apply"
			}]
		},
		"allowHostIPC": false,
		"allowHostDirVolumePlugin": false,
		"allowHostNetwork": false,
		"allowHostPID": false,
		"allowHostPorts": false,
		"allowPrivilegedContainer": false,
		"readOnlyRootFilesystem": false,
		"userNamespaceLevel": "AllowHostLevel",
		"volumes": ["secret"]
	}`)); err != nil {
		t.Fatal(err)
	}
	extracted, err := ext.Extract(u, "provider-kubernetes/test")
	if err != nil {
		t.Fatalf("unexpected error when extracting: %v", err)
	}
	want := map[string]interface{}{
		"apiVersion":         "security.openshift.io/v1",
		"kind":               "SecurityContextConstraints",
		"metadata":           map[string]interface{}{"name": "test-scc"},
		"allowHostIPC":       false,
		"userNamespaceLevel": "AllowHostLevel",
	}
	if diff := cmp.Diff(want, extracted.Object); diff != "" {
		t.Fatalf("-want +got\n%s", diff)
	}
}

type openAPISchemaValidationTestArgs struct {
	gvpath           string
	oapiResponseFile string
}
type openAPISchemaValidationTestWant struct {
	errMessages []string
}

const errCannotValidateReferences = "cannot validate references in OpenAPI schemas: "

func TestOpenApiSchemaValidation(t *testing.T) {
	tests := []struct {
		args openAPISchemaValidationTestArgs
		want openAPISchemaValidationTestWant
		name string
	}{
		{
			name: "ValidOpenAPIDocument",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "validOpenAPIDocument.json",
			},
			want: openAPISchemaValidationTestWant{},
		},
		{
			name: "NonExistentLocalRef",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "localRef-nonExistent.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"local reference #/components/schemas/io.k8s.apimachinery.pkg.apis.meta.v1.IDoNotExist cannot be found in OpenAPI schemas",
				},
			},
		},
		{
			name: "UnexpectedPathLocalRef",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "localRef-unexpected-jsonpath.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"expected local ref with #/components/schemas/{componentName}, got: #/components/foobar/io.k8s.apimachinery.pkg.apis.meta.v1.Preconditions",
				},
			},
		},
		{
			name: "RemoteRefAnotherFolder",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "remoteRef-anotherFolder.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: ../another-folder/document.json#/myElement",
				},
			},
		},
		{
			name: "RemoteRefParentFolder",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "remoteRef-parentFolder.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: ../document.json#/myElement",
				},
			},
		},
		{
			name: "RemoteRefSameFolder",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "remoteRef-sameFolder.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: document.json#/myElement",
				},
			},
		},
		{
			name: "URLRefAnotherServerHTTPS",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "urlRef-another-server-https.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: https://example.local/path/to/your/resource.json#/myElement",
				},
			},
		},
		{
			name: "URLRefAnotherServerSameProtocol",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "urlRef-anotherServer-sameProtocol.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: //anotherserver.example.org/files/example.json",
				},
			},
		},
		{
			name: "URLRef_CanonicalFilePathURL",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "urlRef-canonicalFilePath.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"only local references are supported, got remote URI: file:///path/to/my/files/example.json",
				},
			},
		},
		{
			name: "MultipleRefErrors",
			args: openAPISchemaValidationTestArgs{
				gvpath:           "apis/nop.example.org/v1alpha1",
				oapiResponseFile: "multiple-brokenRefs.json",
			},
			want: openAPISchemaValidationTestWant{
				errMessages: []string{
					errCannotValidateReferences,
					"local reference #/components/schemas/io.k8s.apimachinery.pkg.apis.meta.v1.IDoNotExist cannot be found in OpenAPI schemas",
					"only local references are supported, got remote URI: https://example.local/path/to/your/resource.json#/myElement",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeServer, err := fakeAPIServerBroken(tt.args.oapiResponseFile)
			if err != nil {
				t.Fatalf("cannot initialize mock API server: %v", err)
			}
			rc := &rest.Config{
				Host: fakeServer.URL,
				ContentConfig: rest.ContentConfig{
					NegotiatedSerializer: scheme.Codecs,
					GroupVersion:         &appsv1.SchemeGroupVersion,
				},
			}
			dc, err := discovery.NewDiscoveryClientForConfig(rc)
			if err != nil {
				t.Fatal(err)
			}

			paths, _, err := discoveryPaths(context.TODO(), dc.RESTClient())
			if err != nil {
				t.Fatal(err)
			}

			oapiGV, ok := paths[tt.args.gvpath]
			if !ok {
				t.Fatalf("cannot find path %s in discovery", tt.args.gvpath)
			}

			_, err = newParserFromOpenAPIGroupVersion(context.TODO(), oapiGV)

			if len(tt.want.errMessages) > 0 && err == nil {
				t.Errorf("expected error: %s, but got none", strings.Join(tt.want.errMessages, ","))
			}

			if len(tt.want.errMessages) == 0 && err != nil {
				t.Errorf("expected no error, got: %s", err)
			}

			var diff []string
			for _, errMsg := range tt.want.errMessages {
				if errMsg != "" && !strings.Contains(err.Error(), errMsg) {
					diff = append(diff, fmt.Sprintf("- %s", errMsg))
				}
			}
			if len(diff) > 0 {
				t.Errorf("newParserFromOpenAPIGroupVersion(): expected error to contain messages:\n\t%s,\ngot:\n'''\n%s\n'''", strings.Join(diff, "\n\t"), err)
			}
		})
	}
}

var (
	appsV1GroupVersion                = schema.GroupVersion{Group: "apps", Version: "v1"}
	nopExampleV1alpha1GroupVersion    = schema.GroupVersion{Group: "nop.example.org", Version: "v1alpha1"}
	pkgCrossplaneV1GroupVersion       = schema.GroupVersion{Group: "pkg.crossplane.io", Version: "v1"}
	pkgCrossplaneV1alpha1GroupVersion = schema.GroupVersion{Group: "pkg.crossplane.io", Version: "v1alpha1"}
)

func TestParserCaching(t *testing.T) {
	mockK8sAPIServer, err := newMockAPIServer()
	if err != nil {
		t.Fatalf("cannot initialize mock API server: %v", err)
	}
	rc := &rest.Config{
		Host: mockK8sAPIServer.server.URL,
		ContentConfig: rest.ContentConfig{
			NegotiatedSerializer: scheme.Codecs,
			GroupVersion:         &appsv1.SchemeGroupVersion,
		},
	}
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}

	cache := &GVKParserCache{
		store: map[schema.GroupVersion]*gvkParserCacheEntry{},
	}
	ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
	if err != nil {
		t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
	}

	cachingExt, ok := ext.(*cachingUnstructuredExtractor)
	if !ok {
		t.Fatalf("type assertion failed: expected cachingUnstructuredExtractor, got: %T", ext)
	}
	appsv1ParserBefore, err := cachingExt.getParserForGV(context.TODO(), appsV1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", appsV1GroupVersion, err)
	}

	if len(cachingExt.cache.store) == 0 {
		t.Fatalf("expected parser cache to have one item, got %d", len(cachingExt.cache.store))
	}
	appsv1CacheEntry, ok := cachingExt.cache.store[appsV1GroupVersion]
	if !ok {
		t.Fatalf("failed to find cache entry for %s", appsV1GroupVersion)
	}
	if appsv1CacheEntry.etag != "111" {
		t.Errorf("expected ETag %s, got %s", "111", appsv1CacheEntry.etag)
	}

	xpv1alpha1ParserBefore, err := cachingExt.getParserForGV(context.TODO(), pkgCrossplaneV1alpha1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", pkgCrossplaneV1alpha1GroupVersion, err)
	}

	t.Log(xpv1alpha1ParserBefore.gvks)

	nopv1alpha1parserBefore, err := cachingExt.getParserForGV(context.TODO(), nopExampleV1alpha1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", nopExampleV1alpha1GroupVersion, err)
	}

	if len(cachingExt.cache.store) != 3 {
		t.Fatalf("expected cache to contain 3 items, got %d", len(cachingExt.cache.store))
	}

	// simulate a change in discovery data,
	// some GVs are removed, some have changes
	mockK8sAPIServer.setDiscoveryData(discoveryDataChangedRemoval)

	// apps/v1 should stay the same
	appsv1parserAfter, err := cachingExt.getParserForGV(context.TODO(), appsV1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for GV %s: %v", appsV1GroupVersion, err)
	}
	// assert cached parser is returned for apps/v1
	// directly compare pointers
	if appsv1parserAfter != appsv1ParserBefore {
		t.Fatalf("expected the cached parser for apps/v1, got fresh parser")
	}

	// assert invalidation for pkg.crossplane.io/v1alpha1, that was removed from discovery
	// previous getParserForGV() invocation should already remove the entry
	if _, ok := cachingExt.cache.store[pkgCrossplaneV1alpha1GroupVersion]; ok {
		t.Fatal("expected cached parser entry for pkg.crossplane.io/v1alpha1 to be invalidated, got a cached entry")
	}

	// assert that we cannot get a parser for pkg.crossplane.io/v1alpha1
	// as it is removed from discovery
	_, err = cachingExt.getParserForGV(context.TODO(), pkgCrossplaneV1alpha1GroupVersion)
	if !strings.HasPrefix(err.Error(), "cannot find GroupVersion") {
		t.Fatalf("expected error when getting parser for GV %s, got %s", pkgCrossplaneV1alpha1GroupVersion, err)
	}

	// nop.example.com/v1alpha1 has changed discovery information, so it should be
	// invalidated and removed from the cache by previous getParserForGV() invocations
	// after discovery info changes
	if _, ok := cachingExt.cache.store[nopExampleV1alpha1GroupVersion]; ok {
		t.Fatal("expected cached parser entry for nop.example.com/v1alpha1 to be invalidated, got a cached entry")
	}
	// assert we get a fresh parser for nop.example.com/v1alpha1, whose discovery hash has been changed
	nopv1alpha1parserAfter, err := cachingExt.getParserForGV(context.TODO(), nopExampleV1alpha1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for GV %s: %v", nopExampleV1alpha1GroupVersion, err)
	}
	// directly compare pointers
	if nopv1alpha1parserBefore == nopv1alpha1parserAfter {
		t.Fatalf("expected fresh parser for nop.example.com/v1alpha1, got cached parser")
	}
	// assert the new cache entry with changed ETag
	if entry, ok := cachingExt.cache.store[nopExampleV1alpha1GroupVersion]; !ok {
		t.Fatal("expected a cached parser entry for nop.example.com/v1alpha1, got none")
	} else if entry.etag != "222" {
		t.Fatalf("expected cached parser entry for nop.example.com/v1alpha1 to be updated with ETag %s, got %s", "222", entry.etag)
	}

}

func TestCachingMultipleExtractors(t *testing.T) {

	mockK8sAPIServer, err := newMockAPIServer()
	if err != nil {
		t.Fatalf("cannot initialize mock API server: %v", err)
	}
	rc := &rest.Config{
		Host: mockK8sAPIServer.server.URL,
		ContentConfig: rest.ContentConfig{
			NegotiatedSerializer: scheme.Codecs,
			GroupVersion:         &appsv1.SchemeGroupVersion,
		},
	}
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}

	cache := &GVKParserCache{
		store: map[schema.GroupVersion]*gvkParserCacheEntry{},
	}
	ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
	if err != nil {
		t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
	}

	cachingExt, ok := ext.(*cachingUnstructuredExtractor)
	if !ok {
		t.Fatalf("type assertion failed: expected cachingUnstructuredExtractor, got: %T", ext)
	}

	previousParser, err := cachingExt.getParserForGV(context.TODO(), appsV1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", appsV1GroupVersion, err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// jitter
			time.Sleep(time.Duration(rand.Intn(1000)) * time.Millisecond)
			currentParser, err := cachingExt.getParserForGV(context.TODO(), appsV1GroupVersion)
			if err != nil {
				t.Errorf("unexpected error when getting parser for %s: %v", appsV1GroupVersion, err)
			}
			if currentParser != previousParser {
				t.Errorf("expected cached parser for %s, got a fresh one", appsV1GroupVersion)
			}
		}()
	}
	wg.Wait()
	if len(cachingExt.cache.store) != 1 {
		t.Fatalf("expected cache to contain single entry, got %d", len(cachingExt.cache.store))
	}

}

func TestParserCachingEmptyEtag(t *testing.T) {

	mockK8sAPIServer, err := newMockAPIServer()
	if err != nil {
		t.Fatalf("cannot initialize mock API server: %v", err)
	}
	mockK8sAPIServer.setDiscoveryData(discoveryDataChangedRemoval)
	rc := &rest.Config{
		Host: mockK8sAPIServer.server.URL,
		ContentConfig: rest.ContentConfig{
			NegotiatedSerializer: scheme.Codecs,
			GroupVersion:         &appsv1.SchemeGroupVersion,
		},
	}
	dc, err := discovery.NewDiscoveryClientForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}

	cache := &GVKParserCache{
		store: map[schema.GroupVersion]*gvkParserCacheEntry{},
	}
	ext, err := NewCachingUnstructuredExtractor(context.TODO(), dc, cache)
	if err != nil {
		t.Fatalf("cannot initialize caching unstructured extractor: %v", err)
	}

	cachingExt, ok := ext.(*cachingUnstructuredExtractor)
	if !ok {
		t.Fatalf("type assertion failed: expected cachingUnstructuredExtractor, got: %T", ext)
	}

	// pkg.crossplane.io/v1 is set to return discovery path with no ETag
	// it should be never cached
	previousParser, err := cachingExt.getParserForGV(context.TODO(), pkgCrossplaneV1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", pkgCrossplaneV1GroupVersion, err)
	}
	currentParser, err := cachingExt.getParserForGV(context.TODO(), pkgCrossplaneV1GroupVersion)
	if err != nil {
		t.Fatalf("unexpected error when getting parser for %s: %v", pkgCrossplaneV1GroupVersion, err)
	}
	if currentParser == previousParser {
		t.Fatalf("expected fresh parser for %s, got a cached one", pkgCrossplaneV1GroupVersion)
	}

	if _, ok := cachingExt.cache.store[pkgCrossplaneV1GroupVersion]; ok {
		t.Fatalf("expected no parser caching for %s, got a cache entry", pkgCrossplaneV1GroupVersion)
	}

}
