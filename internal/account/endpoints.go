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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// defaultEndpointHosts are the hosts that serve Hyperbolic's API: production,
// and the original domain, which is kept for existing integrations.
var defaultEndpointHosts = []string{"api.hyperbolic.ai", "api.hyperbolic.xyz"}

// ErrEndpointNotAllowed reports a config whose endpoint is not one the
// operator sends API keys to.
var ErrEndpointNotAllowed = errors.New("endpoint not allowed")

// EndpointPolicy decides which endpoints the operator sends API keys to.
// Someone who may edit a ProviderConfig may not be allowed to read the Secret
// it names, so the endpoint cannot be trusted just because it is in the spec.
//
// The zero value allows Hyperbolic's own API and loopback addresses, which
// are the operator's own pod or, in development, the developer's machine.
type EndpointPolicy struct {
	// extra holds more allowed hosts, as hostPort returns them.
	extra map[string]bool
}

// NewEndpointPolicy returns a policy that also allows hosts: a comma-separated
// list of host names or addresses, each with an optional port. Without a port,
// only 443 is allowed.
func NewEndpointPolicy(hosts string) (EndpointPolicy, error) {
	p := EndpointPolicy{extra: map[string]bool{}}
	for h := range strings.SplitSeq(hosts, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		u, err := url.Parse("https://" + h)
		if err != nil || u.Hostname() == "" || u.String() != "https://"+u.Host || strings.Contains(h, "*") {
			return EndpointPolicy{}, fmt.Errorf("invalid endpoint host %q: want a host name with an optional port, such as api.example.com or api.example.com:8443", h)
		}
		p.extra[hostPort(u)] = true
	}
	return p, nil
}

// Check returns ErrEndpointNotAllowed if endpoint is not allowed. It says
// nothing about the scheme: the SDK refuses plain http except on loopback.
func (p EndpointPolicy) Check(endpoint string) error {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return fmt.Errorf("%w: invalid URL: %w", ErrEndpointNotAllowed, err)
	}
	if isASCII(u.Hostname()) {
		if isLoopback(u.Hostname()) || p.extra[hostPort(u)] {
			return nil
		}
		for _, h := range defaultEndpointHosts {
			if hostPort(u) == net.JoinHostPort(h, "443") {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: the operator does not send API keys to %+q. If this host should receive them, "+
		"whoever installs the operator can allow it with the chart's allowedEndpointHosts value "+
		"or the --allowed-endpoint-hosts flag", ErrEndpointNotAllowed, u.Host)
}

// hostPort is the host u connects to, in lower case, and its port.
func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// isASCII reports whether host is written in ASCII, as every allowed host is.
// The HTTP client converts any other name to its ASCII form (xn--...) by rules
// that differ from strings.ToLower, so comparing it as written would not say
// which host it reaches.
func isASCII(host string) bool {
	return !strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII })
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sameOriginRedirects follows a redirect only within the scheme and host the
// request was sent to, so an allowed endpoint cannot pass a request, and with
// it possibly the API key, on to a host that is not. Any other redirect is
// returned as the response, which the SDK reports as an error.
func sameOriginRedirects(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if len(via) >= 10 || req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return http.ErrUseLastResponse
	}
	return nil
}
