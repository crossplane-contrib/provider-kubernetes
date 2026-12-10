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
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
				TLSClientConfig: rest.TLSClientConfig{
					CertData: []byte("kubeconfig-certificate"),
					KeyData:  []byte("kubeconfig-key"),
				},
			}
			err := WrapRESTConfig(rc, []byte(tc.creds))
			if diff := cmp.Diff(tc.want.err, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("\n%s\nWrapRESTConfig(...): -want error, +got error:\n%s", tc.reason, diff)
			}
			cleared := rc.BearerToken == "" && rc.Username == "" && rc.Password == "" && rc.ExecProvider == nil &&
				rc.CertData == nil && rc.KeyData == nil && rc.WrapTransport != nil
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
			tr := &transport{base: api, source: newTokenSource(func() (string, error) {
				if tc.args.requestErr != nil {
					return "", tc.args.requestErr
				}
				tokenRequests++
				return fmt.Sprintf("token-%d", tokenRequests), nil
			})}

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

func TestTokenSource(t *testing.T) {
	errBoom := errors.New("boom")
	type args struct {
		results       []error
		hang          bool
		timeout       time.Duration
		cancelOnLogin bool
		calls         []time.Duration
	}
	type want struct {
		tokens   []string
		errs     []error
		requests int32
	}
	cases := map[string]struct {
		reason string
		args   args
		want   want
	}{
		"SharesToken": {
			reason: "Requests should share the token of one login.",
			args:   args{results: []error{nil}, calls: []time.Duration{0, 0}},
			want: want{
				tokens:   []string{"token-1", "token-1"},
				errs:     []error{nil, nil},
				requests: 1,
			},
		},
		"RemembersFailure": {
			reason: "A request within the retry delay of a failed login should get its error without a new login.",
			args:   args{results: []error{errBoom}, calls: []time.Duration{0, 5 * time.Second}},
			want: want{
				tokens:   []string{"", ""},
				errs:     []error{cmpopts.AnyError, cmpopts.AnyError},
				requests: 1,
			},
		},
		"RetriesAfterDelay": {
			reason: "A request after the retry delay of a failed login should log in again.",
			args:   args{results: []error{errBoom, nil}, calls: []time.Duration{0, 10 * time.Second}},
			want: want{
				tokens:   []string{"", "token-2"},
				errs:     []error{cmpopts.AnyError, nil},
				requests: 2,
			},
		},
		"DoublesRetryDelay": {
			reason: "The retry delay should double with each consecutive failed login.",
			args: args{
				results: []error{errBoom, errBoom, nil},
				calls:   []time.Duration{0, 10 * time.Second, 25 * time.Second, 30 * time.Second},
			},
			want: want{
				tokens:   []string{"", "", "", "token-3"},
				errs:     []error{cmpopts.AnyError, cmpopts.AnyError, cmpopts.AnyError, nil},
				requests: 3,
			},
		},
		"AbandonsHangingLogin": {
			reason: "A login without a response should fail after the timeout, like any failed login.",
			args:   args{hang: true, timeout: 10 * time.Millisecond, calls: []time.Duration{0, 5 * time.Second}},
			want: want{
				tokens:   []string{"", ""},
				errs:     []error{cmpopts.AnyError, cmpopts.AnyError},
				requests: 1,
			},
		},
		"StopsWaitingWhenContextDone": {
			reason: "A request should stop waiting for a login when its context is done.",
			args:   args{hang: true, timeout: time.Hour, cancelOnLogin: true, calls: []time.Duration{0}},
			want: want{
				tokens:   []string{""},
				errs:     []error{context.Canceled},
				requests: 1,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var requests atomic.Int32
			s := newTokenSource(func() (string, error) {
				n := requests.Add(1)
				if tc.args.cancelOnLogin {
					cancel()
				}
				if tc.args.hang {
					<-release
					return "", errBoom
				}
				if err := tc.args.results[n-1]; err != nil {
					return "", err
				}
				return fmt.Sprintf("token-%d", n), nil
			})
			if tc.args.timeout != 0 {
				s.timeout = tc.args.timeout
			}
			clock := &fakeClock{now: time.Unix(0, 0)}
			s.now = clock.Now

			got := want{}
			start := clock.Now()
			for _, offset := range tc.args.calls {
				clock.Set(start.Add(offset))
				token, err := s.Token(ctx)
				got.tokens = append(got.tokens, token)
				got.errs = append(got.errs, err)
			}
			got.requests = requests.Load()

			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(want{}), cmpopts.EquateErrors()); diff != "" {
				t.Errorf("\n%s\nToken(...): -want, +got:\n%s", tc.reason, diff)
			}
		})
	}
}

func TestTokenSourceConcurrentRequests(t *testing.T) {
	cases := map[string]struct {
		reason   string
		requests int
	}{
		"ShareOneLogin": {
			reason:   "Requests waiting for a login at the same time should share it.",
			requests: 50,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			var logins atomic.Int32
			s := newTokenSource(func() (string, error) {
				logins.Add(1)
				<-release
				return "token-1", nil
			})

			var wg sync.WaitGroup
			tokens := make([]string, tc.requests)
			for i := range tc.requests {
				wg.Add(1)
				go func() {
					defer wg.Done()
					tokens[i], _ = s.Token(context.Background())
				}()
			}
			for logins.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			close(release)
			wg.Wait()

			want := make([]string, tc.requests)
			for i := range want {
				want[i] = "token-1"
			}
			if diff := cmp.Diff(want, tokens); diff != "" {
				t.Errorf("\n%s\nToken(...): -want tokens, +got tokens:\n%s", tc.reason, diff)
			}
			if diff := cmp.Diff(int32(1), logins.Load()); diff != "" {
				t.Errorf("\n%s\nToken(...): -want logins, +got logins:\n%s", tc.reason, diff)
			}
		})
	}
}

// fakeClock is a clock the test sets.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}
