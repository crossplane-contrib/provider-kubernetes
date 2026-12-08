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

package openshift

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestWrapRESTConfig(t *testing.T) {
	type want struct {
		err     error
		cleared bool
	}
	cases := map[string]struct {
		reason string
		creds  string
		want   want
	}{
		"Valid": {
			reason: "Valid credentials should replace the kubeconfig's user authentication.",
			creds:  `{"username":"developer","password":"s3cr3t"}`,
			want:   want{cleared: true},
		},
		"InvalidJSON": {
			reason: "Credentials that aren't JSON should be rejected.",
			creds:  `developer:s3cr3t`,
			want:   want{err: cmpopts.AnyError},
		},
		"MissingUsername": {
			reason: "Credentials without a username should be rejected.",
			creds:  `{"username":" ","password":"s3cr3t"}`,
			want:   want{err: cmpopts.AnyError},
		},
		"MissingPassword": {
			reason: "Credentials without a password should be rejected.",
			creds:  `{"username":"developer"}`,
			want:   want{err: cmpopts.AnyError},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rc := &rest.Config{
				Host:         "https://api.example.org:6443",
				BearerToken:  "kubeconfig-token",
				Username:     "kubeconfig-user",
				Password:     "kubeconfig-password",
				ExecProvider: &clientcmdapi.ExecConfig{Command: "oc"},
			}
			err := WrapRESTConfig(rc, []byte(tc.creds))
			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("\n%s\nWrapRESTConfig(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			cleared := rc.BearerToken == "" && rc.Username == "" && rc.Password == "" && rc.ExecProvider == nil && rc.WrapTransport != nil
			if diff := cmp.Diff(tc.want.cleared, cleared); diff != "" {
				t.Errorf("\n%s\nWrapRESTConfig(...): -want kubeconfig authentication replaced, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTransport(t *testing.T) {
	errBoom := errors.New("boom")
	type args struct {
		rejected   []string
		body       string
		requests   int
		requestErr error
	}
	type want struct {
		err           error
		statuses      []int
		tokens        []string
		bodies        []string
		tokenRequests int
	}
	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"ReusesToken": {
			reason: "Requests should share one access token while the API server accepts it.",
			args:   args{requests: 2},
			want: want{
				statuses:      []int{http.StatusOK, http.StatusOK},
				tokens:        []string{"token-1", "token-1"},
				tokenRequests: 1,
			},
		},
		"RequestsNewTokenWhenRejected": {
			reason: "A request rejected because its token expired should be retried once with a new token.",
			args:   args{rejected: []string{"token-1"}, requests: 2},
			want: want{
				statuses:      []int{http.StatusOK, http.StatusOK},
				tokens:        []string{"token-1", "token-2", "token-2"},
				tokenRequests: 2,
			},
		},
		"ResendsBody": {
			reason: "A retried request should send its body again.",
			args:   args{rejected: []string{"token-1"}, body: "payload", requests: 1},
			want: want{
				statuses:      []int{http.StatusOK},
				tokens:        []string{"token-1", "token-2"},
				bodies:        []string{"payload", "payload"},
				tokenRequests: 2,
			},
		},
		"StaysRejected": {
			reason: "A request rejected with a new token too should return the API server's response.",
			args:   args{rejected: []string{"token-1", "token-2"}, requests: 1},
			want: want{
				statuses:      []int{http.StatusUnauthorized},
				tokens:        []string{"token-1", "token-2"},
				tokenRequests: 2,
			},
		},
		"TokenRequestFails": {
			reason: "A failed token request should fail the API request.",
			args:   args{requestErr: errBoom, requests: 1},
			want:   want{err: errBoom},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api := &apiServer{rejected: tc.args.rejected}
			tokenRequests := 0
			tr := &transport{base: api, source: &tokenSource{request: func() (string, error) {
				if tc.args.requestErr != nil {
					return "", tc.args.requestErr
				}
				tokenRequests++
				return fmt.Sprintf("token-%d", tokenRequests), nil
			}}}

			var statuses []int
			for range tc.args.requests {
				var body io.Reader
				if tc.args.body != "" {
					body = strings.NewReader(tc.args.body)
				}
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.example.org:6443/api", body)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := tr.RoundTrip(req)
				if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
					t.Fatalf("\n%s\nRoundTrip(...): -want error, +got error:\n%s", tc.reason, diff)
				}
				if err != nil {
					break
				}
				statuses = append(statuses, resp.StatusCode)
				_ = resp.Body.Close()
			}

			got := want{err: tc.want.err, statuses: statuses, tokens: api.tokens, bodies: api.bodies, tokenRequests: tokenRequests}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(want{}), cmpopts.EquateErrors(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("\n%s\nRoundTrip(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

// apiServer is an API server that rejects the listed tokens and records the
// token and body of every request it receives.
type apiServer struct {
	rejected []string
	tokens   []string
	bodies   []string
}

func (s *apiServer) RoundTrip(req *http.Request) (*http.Response, error) {
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	s.tokens = append(s.tokens, token)
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		s.bodies = append(s.bodies, string(b))
	}
	status := http.StatusOK
	for _, r := range s.rejected {
		if r == token {
			status = http.StatusUnauthorized
		}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}
