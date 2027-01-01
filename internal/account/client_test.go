/*
Copyright 2026 Hyperbolic Labs, Inc.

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

package account

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
)

func TestEndpointPolicyCheck(t *testing.T) {
	custom, err := NewEndpointPolicy(" gateway.example.com, Staging.example.com:8443,,")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, endpoint    string
		byDefault, custom bool
	}{
		{"production", hyperbolic.DefaultBaseURL, true, true},
		{"production with a path, port and other case", "https://API.hyperbolic.ai:443/", true, true},
		{"the original domain", "https://api.hyperbolic.xyz", true, true},
		{"loopback test servers", "http://127.0.0.1:8080", true, true},
		{"loopback over IPv6", "http://[::1]:8080", true, true},
		{"localhost", "http://localhost:8080", true, true},
		{"an allowed host", "https://gateway.example.com/hyperbolic", false, true},
		{"an allowed host on its port", "https://staging.example.com:8443", false, true},
		{"an allowed host on another port", "https://gateway.example.com:8443", false, false},
		{"an allowed host without its port", "https://staging.example.com", false, false},
		{"another host", "https://example.com", false, false},
		{"production on another port", "https://api.hyperbolic.ai:8443", false, false},
		{"another host in the same domain", "https://other.hyperbolic.ai", false, false},
		{"a host that ends with an allowed one", "https://notapi.hyperbolic.ai", false, false},
		{"a host that starts with an allowed one", "https://api.hyperbolic.ai.example.com", false, false},
		{"an allowed host as user info", "https://api.hyperbolic.ai@example.com", false, false},
		{"an allowed host in the path", "https://example.com/api.hyperbolic.ai", false, false},
		{"a host that starts with localhost", "https://localhost.example.com", false, false},
		{"the unspecified address", "https://0.0.0.0", false, false},
		{"a private address", "https://10.0.0.1", false, false},
		{"a host that is not ASCII, but is an allowed one in lower case", "https://api.hyperbol\u0130c.ai", false, false},
		{"the same host, escaped", "https://api.hyperbol%C4%B0c.ai", false, false},
		{"an allowed host with a trailing dot", "https://api.hyperbolic.ai.", false, false},
		{"no host", "https://", false, false},
		{"not a URL", "https://[", false, false},
	} {
		for policy, want := range map[*EndpointPolicy]bool{{}: tc.byDefault, &custom: tc.custom} {
			err := policy.Check(tc.endpoint)
			if (err == nil) != want {
				t.Errorf("%s: Check(%q) with %v = %v, want allowed %v", tc.name, tc.endpoint, policy.extra, err, want)
			}
			if err != nil && !errors.Is(err, ErrEndpointNotAllowed) {
				t.Errorf("%s: err = %v, want ErrEndpointNotAllowed", tc.name, err)
			}
		}
	}
}

func TestNewEndpointPolicyRejectsWhatIsNotAHost(t *testing.T) {
	for _, hosts := range []string{"https://example.com", "example.com/path", "*.example.com", "user@example.com", "example.com?x", "example.com#x", "example.com:port", ":8443", "two words", "b\u00fccher.example"} {
		if _, err := NewEndpointPolicy(hosts); err == nil {
			t.Errorf("NewEndpointPolicy(%q) was accepted", hosts)
		}
	}
	for _, hosts := range []string{"", " , ", "example.com", "xn--bcher-kva.example", "10.0.0.1:8443", "[2001:db8::1]:8443"} {
		if _, err := NewEndpointPolicy(hosts); err != nil {
			t.Errorf("NewEndpointPolicy(%q): %v", hosts, err)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientFactorySendsTheKeyOnlyToAllowedEndpoints(t *testing.T) {
	var sent []string
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.URL.Host+" "+r.Header.Get("Authorization"))
		return nil, errors.New("no network in tests")
	})
	custom, err := NewEndpointPolicy("gateway.example.com")
	if err != nil {
		t.Fatal(err)
	}

	hc, err := NewClientFactory("test", transport, EndpointPolicy{})("https://gateway.example.com", "sk_test")
	if !errors.Is(err, ErrEndpointNotAllowed) {
		t.Errorf("err = %v, want ErrEndpointNotAllowed", err)
	}
	if err != nil && strings.Contains(err.Error(), "sk_test") {
		t.Errorf("the error shows the API key: %v", err)
	}
	if hc != nil {
		_, _ = GetBalance(context.Background(), hc)
	}
	if len(sent) > 0 {
		t.Fatalf("sent %q to a host that is not allowed", sent)
	}

	for policy, endpoint := range map[*EndpointPolicy]string{{}: hyperbolic.DefaultBaseURL, &custom: "https://gateway.example.com"} {
		sent = nil
		hc, err := NewClientFactory("test", transport, *policy)(endpoint, "sk_test")
		if err != nil {
			t.Fatalf("%s: %v", endpoint, err)
		}
		_, _ = GetBalance(context.Background(), hc)
		if want := strings.TrimPrefix(endpoint, "https://") + " Bearer sk_test"; len(sent) != 1 || sent[0] != want {
			t.Errorf("sent %q, want %q", sent, want)
		}
	}
}

func TestClientsStayOnTheEndpointsOriginWhenRedirected(t *testing.T) {
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere++
		_, _ = w.Write([]byte("{}"))
	}))
	defer other.Close()
	followed := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/away/"):
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case r.URL.Path == "/here":
			followed++
			_, _ = w.Write([]byte("{}"))
		default:
			http.Redirect(w, r, "/here", http.StatusTemporaryRedirect)
		}
	}))
	defer api.Close()

	newClient := NewClientFactory("test", nil, EndpointPolicy{})
	get := func(endpoint string) error {
		hc, err := newClient(endpoint, "sk_test")
		if err != nil {
			t.Fatal(err)
		}
		_, err = GetBalance(context.Background(), hc)
		return err
	}
	if err := get(api.URL); err != nil || followed != 1 {
		t.Errorf("a redirect on the same host: err = %v, followed %d times, want once", err, followed)
	}
	if err := get(api.URL + "/away"); hyperbolic.StatusCode(err) != http.StatusTemporaryRedirect || elsewhere != 0 {
		t.Errorf("a redirect to another host: err = %v, reached it %d times, want the redirect as an error", err, elsewhere)
	}
}
