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

// Package openshift authenticates to OpenShift clusters with a username and
// password, exchanged for an OAuth access token the way `oc login` does.
package openshift

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/openshift/library-go/pkg/oauth/tokenrequest"
	"github.com/openshift/library-go/pkg/oauth/tokenrequest/challengehandlers"
	"k8s.io/client-go/rest"

	"github.com/crossplane/crossplane-runtime/v2/pkg/errors"
)

const errRequestToken = "cannot request an OAuth access token from the OpenShift OAuth server"

// credentials is the JSON held in the identity Secret.
type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func parseCredentials(creds []byte) (credentials, error) {
	var c credentials
	if err := json.Unmarshal(creds, &c); err != nil {
		return credentials{}, errors.Wrap(err, "cannot parse OpenShift credentials")
	}
	c.Username = strings.TrimSpace(c.Username)
	if c.Username == "" || c.Password == "" {
		return credentials{}, errors.New("OpenShift credentials must contain a non-empty username and password")
	}
	return c, nil
}

// WrapRESTConfig configures rc to authenticate to an OpenShift cluster with
// an OAuth access token requested with the username and password in creds.
// The token is requested on the first API request, and again when the API
// server rejects it, typically because it expired. Any other user
// authentication configured by the kubeconfig is cleared.
func WrapRESTConfig(rc *rest.Config, creds []byte) error {
	c, err := parseCredentials(creds)
	if err != nil {
		return err
	}

	// The OAuth server is found through the API server, and is trusted with
	// the API server's TLS configuration, without the user authentication.
	login := rest.AnonymousClientConfig(rc)
	ts := &tokenSource{request: func() (string, error) {
		return requestToken(login, c.Username, c.Password)
	}}

	rc.BearerToken = ""
	rc.BearerTokenFile = ""
	rc.Username = ""
	rc.Password = ""
	rc.ExecProvider = nil
	rc.AuthProvider = nil
	rc.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &transport{base: rt, source: ts}
	})
	return nil
}

// requestToken requests an OAuth access token the way `oc login` does with a
// username and password: the OpenShift CLI's OAuth client answers the OAuth
// server's basic authentication challenge.
func requestToken(rc *rest.Config, username, password string) (string, error) {
	// A handler answers a single challenge, so each request needs its own.
	h := challengehandlers.NewBasicChallengeHandler(rc.Host, "", nil, nil, nil, username, password)
	t, err := tokenrequest.RequestTokenWithChallengeHandlers(rc, h)
	return t, errors.Wrap(err, errRequestToken)
}

// tokenSource holds the access token shared by every request of a client.
type tokenSource struct {
	request func() (string, error)

	mu    sync.Mutex
	token string
}

// Token returns the current access token, requesting one if there is none.
func (s *tokenSource) Token() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" {
		return s.token, nil
	}
	t, err := s.request()
	if err != nil {
		return "", err
	}
	s.token = t
	return t, nil
}

// Invalidate drops token if it's still the current access token. Requests
// rejected with the same token then lead to a single new token request.
func (s *tokenSource) Invalidate(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token = ""
	}
}

// transport authenticates requests with the access token of source. When the
// API server rejects the token, it requests a new one and retries the
// request once.
type transport struct {
	base   http.RoundTripper
	source *tokenSource
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.source.Token()
	if err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(withBearerToken(req, token))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}

	t.source.Invalidate(token)
	if req.Body != nil && req.GetBody == nil {
		// The body can't be sent again. The next request gets a new token.
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	retry, err := t.source.Token()
	if err != nil {
		return nil, err
	}
	r := withBearerToken(req, retry)
	if req.GetBody != nil {
		if r.Body, err = req.GetBody(); err != nil {
			return nil, errors.Wrap(err, "cannot send the request body again")
		}
	}
	return t.base.RoundTrip(r)
}

// WrappedRoundTripper returns the round tripper this one wraps.
func (t *transport) WrappedRoundTripper() http.RoundTripper {
	return t.base
}

func withBearerToken(req *http.Request, token string) *http.Request {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}
