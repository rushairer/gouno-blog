package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

type HTTPProvider struct {
	name, vendor, baseURL, key, model, protocolMode, streamMode string
	client                                        *http.Client
}

type upstreamHTTPError struct {
	Provider   string
	StatusCode int
	Body       string
	Evidence   RequestEvidence
}

type upstreamTransportError struct {
	Provider string
	Cause    error
	Evidence RequestEvidence
}

func (e *upstreamTransportError) Error() string { return e.Cause.Error() }
func (e *upstreamTransportError) Unwrap() error { return e.Cause }

func RequestEvidenceFromError(err error) RequestEvidence {
	var httpErr *upstreamHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Evidence
	}
	var transportErr *upstreamTransportError
	if errors.As(err, &transportErr) {
		return transportErr.Evidence
	}
	return RequestEvidence{}
}

func (e *upstreamHTTPError) Error() string {
	return fmt.Sprintf("upstream %s returned %d: %s", e.Provider, e.StatusCode, e.Body)
}

func requiresStreamingFallback(err error) bool {
	var upstreamErr *upstreamHTTPError
	if !errors.As(err, &upstreamErr) {
		return false
	}
	if upstreamErr.StatusCode != http.StatusBadRequest && upstreamErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	message := strings.ToLower(upstreamErr.Body)
	for _, hint := range []string{
		"stream must be true",
		"stream must be set to true",
		"stream must be enabled",
		"stream is required",
		"streaming is required",
		"streaming required",
		"requires streaming",
		"set stream to true",
		"only support stream",
		"only supports stream",
		"only support streaming",
		"only supports streaming",
	} {
		if strings.Contains(message, hint) {
			return true
		}
	}
	return false
}

func (p *HTTPProvider) ProtocolMode() string { return p.protocolMode }
func (p *HTTPProvider) StreamMode() string   { return p.streamMode }

func NewHTTPProvider(name, baseURL, key, model string, allowedHosts []string, timeout time.Duration) (*HTTPProvider, error) {
	return NewHTTPProviderWithConfig(name, baseURL, key, model, "", "auto", allowedHosts, timeout)
}

func NewHTTPProviderWithMode(name, baseURL, key, model, protocolMode string, allowedHosts []string, timeout time.Duration) (*HTTPProvider, error) {
	return NewHTTPProviderWithConfig(name, baseURL, key, model, protocolMode, "auto", allowedHosts, timeout)
}

func NewHTTPProviderWithConfig(name, baseURL, key, model, protocolMode, streamMode string, allowedHosts []string, timeout time.Duration) (*HTTPProvider, error) {
	return NewHTTPProviderWithVendorConfig(name, "", baseURL, key, model, protocolMode, streamMode, allowedHosts, timeout)
}

func NewHTTPProviderWithVendorConfig(name, vendor, baseURL, key, model, protocolMode, streamMode string, allowedHosts []string, timeout time.Duration) (*HTTPProvider, error) {
	if name != "openai" && name != "anthropic" && name != "gemini" {
		return nil, fmt.Errorf("unsupported provider %q", name)
	}
	vendor = strings.ToLower(strings.TrimSpace(vendor))
	if vendor == "" {
		switch name {
		case "openai":
			vendor = "openai"
		case "anthropic":
			vendor = "anthropic"
		case "gemini":
			vendor = "google"
		}
	}
	if err := ValidateUpstreamURL(context.Background(), baseURL, allowedHosts); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if key == "" || model == "" {
		return nil, fmt.Errorf("%s: API key and model are required", name)
	}
	if streamMode == "" {
		streamMode = "auto"
	}
	return &HTTPProvider{
		name: name, vendor: vendor,
		baseURL: strings.TrimRight(baseURL, "/"), key: key, model: model,
		protocolMode: protocolMode, streamMode: streamMode,
		client: &http.Client{
			Timeout:   timeout,
			Transport: safeTransport(allowedHosts, timeout),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func ValidateUpstreamURL(ctx context.Context, baseURL string, allowedHosts []string) error {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Hostname() == "" {
		return errors.New("invalid upstream base_url")
	}
	host := strings.ToLower(parsed.Hostname())
	explicitlyAllowed := containsHost(allowedHosts, host)
	syntheticDNSAllowed := !isIPAddress(host)
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && explicitlyAllowed && isLoopbackHost(host)) {
		return errors.New("upstream URL must use HTTPS")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("upstream base_url cannot contain a query or fragment")
	}
	addresses, err := resolveHost(ctx, host)
	if err != nil {
		return err
	}
	return validateAddresses(addresses, explicitlyAllowed, syntheticDNSAllowed)
}

func safeTransport(allowedHosts []string, timeout time.Duration) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, errors.New("invalid upstream address")
			}
			addresses, err := resolveHost(ctx, host)
			if err != nil {
				return nil, err
			}
			explicitlyAllowed := containsHost(allowedHosts, host)
			syntheticDNSAllowed := !isIPAddress(host)
			if err := validateAddresses(addresses, explicitlyAllowed, syntheticDNSAllowed); err != nil {
				return nil, err
			}
			for _, candidate := range addresses {
				if isUsableAddress(candidate, explicitlyAllowed, syntheticDNSAllowed) {
					return dialer.DialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
				}
			}
			return nil, errors.New("upstream host has no permitted address")
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
}

// NewSafeHTTPClient returns the same SSRF-hardened client used by chat
// providers. Callers still need to validate and normalize their base URL.
func NewSafeHTTPClient(allowedHosts []string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: safeTransport(allowedHosts, timeout),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func resolveHost(ctx context.Context, host string) ([]netip.Addr, error) {
	if parsed, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{parsed.Unmap()}, nil
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupNetIP(resolveCtx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("upstream host could not be resolved")
	}
	for index := range addresses {
		addresses[index] = addresses[index].Unmap()
	}
	return addresses, nil
}

func validateAddresses(addresses []netip.Addr, explicitlyAllowed, syntheticDNSAllowed bool) error {
	for _, address := range addresses {
		if isNeverAllowedAddress(address) {
			return errors.New("upstream host resolves to a forbidden address")
		}
		if syntheticDNSAllowed && isSyntheticDNSAddress(address) {
			continue
		}
		if !explicitlyAllowed && !isPublicAddress(address) {
			return errors.New("private upstream host requires explicit allowlisting")
		}
	}
	return nil
}

func isUsableAddress(address netip.Addr, explicitlyAllowed, syntheticDNSAllowed bool) bool {
	return !isNeverAllowedAddress(address) &&
		(explicitlyAllowed || isPublicAddress(address) ||
			(syntheticDNSAllowed && isSyntheticDNSAddress(address)))
}

func isNeverAllowedAddress(address netip.Addr) bool {
	address = address.Unmap()
	return !address.IsValid() || address.IsUnspecified() || address.IsMulticast() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast()
}

func isPublicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() ||
		address.IsMulticast() || address.IsUnspecified() {
		return false
	}
	return !slices.ContainsFunc(nonPublicUpstreamPrefixes, func(prefix netip.Prefix) bool {
		return prefix.Contains(address)
	})
}

var nonPublicUpstreamPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("2001:db8::/32"),
}

var syntheticDNSPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isSyntheticDNSAddress(address netip.Addr) bool {
	return syntheticDNSPrefix.Contains(address.Unmap())
}

func isIPAddress(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil
}

func containsHost(allowedHosts []string, host string) bool {
	return slices.ContainsFunc(allowedHosts, func(allowed string) bool {
		return strings.EqualFold(strings.TrimSpace(allowed), host)
	})
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

func (p *HTTPProvider) Name() string  { return p.name }
func (p *HTTPProvider) Model() string { return p.model }

func resolveProviderTargetURL(providerName, vendor, baseURL, endpointPath string) string {
	baseURL = strings.TrimRight(baseURL, "/")
	parsed, _ := url.Parse(baseURL)
	basePath := ""
	host := ""
	if parsed != nil {
		basePath = strings.TrimRight(parsed.Path, "/")
		host = strings.ToLower(parsed.Hostname())
	}

	// OpenAI-compatible SDK base URLs represent the API root, which is not
	// universally /v1. Vendor-specific prefixes such as /api/v3,
	// /compatible-mode/v1 and /v2 therefore own their version/path segment for
	// every OpenAI resource (Chat, Responses, Images, etc.).
	// DeepSeek's official pathless root follows the same SDK-root semantics.
	if providerName == "openai" && strings.HasPrefix(endpointPath, "/v1/") {
		resourcePath := strings.TrimPrefix(endpointPath, "/v1")
		if basePath != "" && basePath != "/" {
			return baseURL + resourcePath
		}
		if vendor == "deepseek" && host == "api.deepseek.com" {
			return baseURL + resourcePath
		}
	}

	// Preserve the existing native API normalization for bases that already end
	// in the version segment.
	if strings.HasSuffix(baseURL, "/v1beta") && strings.HasPrefix(endpointPath, "/v1beta/") {
		baseURL = strings.TrimSuffix(baseURL, "/v1beta")
	} else if strings.HasSuffix(baseURL, "/v1") &&
		(strings.HasPrefix(endpointPath, "/v1/") || strings.HasPrefix(endpointPath, "/v1beta/")) {
		baseURL = strings.TrimSuffix(baseURL, "/v1")
	}
	return baseURL + endpointPath
}

func (p *HTTPProvider) do(ctx context.Context, path string, body any) (*http.Response, error) {
	return p.doWithHeaders(ctx, path, body, nil)
}

func boundedEvidenceValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 512 {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return value
}

func (p *HTTPProvider) responseEvidence(resp *http.Response, clientRequestIDSent bool) RequestEvidence {
	evidence := RequestEvidence{ClientRequestIDSent: clientRequestIDSent}
	if resp == nil {
		return evidence
	}
	switch p.vendor {
	case "openai":
		evidence.RequestID = boundedEvidenceValue(resp.Header.Get("x-request-id"))
		evidence.AccountID = boundedEvidenceValue(resp.Header.Get("openai-organization"))
	case "anthropic":
		evidence.RequestID = boundedEvidenceValue(resp.Header.Get("request-id"))
		evidence.AccountID = boundedEvidenceValue(resp.Header.Get("anthropic-organization-id"))
		evidence.WorkspaceID = boundedEvidenceValue(resp.Header.Get("anthropic-workspace-id"))
	}
	return evidence
}

func (p *HTTPProvider) officialOpenAIClientRequestHeaders(clientRequestID string) map[string]string {
	clientRequestID = strings.TrimSpace(clientRequestID)
	if p == nil || p.vendor != "openai" || clientRequestID == "" || len(clientRequestID) > 512 {
		return nil
	}
	parsed, err := url.Parse(p.baseURL)
	if err != nil || !strings.EqualFold(parsed.Hostname(), "api.openai.com") {
		return nil
	}
	for _, r := range clientRequestID {
		if r < 0x20 || r > 0x7e {
			return nil
		}
	}
	return map[string]string{"X-Client-Request-Id": clientRequestID}
}

func (p *HTTPProvider) doWithHeaders(ctx context.Context, path string, body any, extraHeaders map[string]string) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	targetURL := resolveProviderTargetURL(p.name, p.vendor, p.baseURL, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.name == "openai" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	} else if p.name == "gemini" {
		req.Header.Set("x-goog-api-key", p.key)
	} else {
		req.Header.Set("x-api-key", p.key)
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	for key, value := range extraHeaders {
		if strings.TrimSpace(key) != "" && strings.TrimSpace(value) != "" {
			req.Header.Set(key, value)
		}
	}
	clientRequestIDSent := strings.TrimSpace(req.Header.Get("X-Client-Request-Id")) != ""
	audit, dispatchID, err := beginTextDispatch(ctx, path, body)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if finishErr := finishTextDispatch(ctx, audit, dispatchID, TextDispatchOutcome{Status: "transport_unknown"}); finishErr != nil {
			return nil, finishErr
		}
		if clientRequestIDSent || audit != nil {
			return nil, &upstreamTransportError{
				Provider: p.name, Cause: err,
				Evidence: RequestEvidence{ClientRequestIDSent: clientRequestIDSent},
			}
		}
		return nil, err
	}
	evidence := p.responseEvidence(resp, clientRequestIDSent)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		limited, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		bodyText := strings.TrimSpace(string(limited))
		if evidence.RequestID == "" && p.vendor == "anthropic" {
			var decoded struct {
				RequestID string `json:"request_id"`
			}
			if json.Unmarshal(limited, &decoded) == nil {
				evidence.RequestID = boundedEvidenceValue(decoded.RequestID)
			}
		}
		if finishErr := finishTextDispatch(ctx, audit, dispatchID, TextDispatchOutcome{
			Status: "http_error", HTTPStatus: resp.StatusCode, Evidence: evidence,
		}); finishErr != nil {
			return nil, finishErr
		}
		return nil, &upstreamHTTPError{
			Provider: p.name, StatusCode: resp.StatusCode, Body: bodyText, Evidence: evidence,
		}
	}
	// This records HTTP response headers only. Parsing, streamed completion,
	// model usage and billing remain separate facts.
	if finishErr := finishTextDispatch(ctx, audit, dispatchID, TextDispatchOutcome{
		Status: "response_received", HTTPStatus: resp.StatusCode, Evidence: evidence,
	}); finishErr != nil {
		_ = resp.Body.Close()
		return nil, finishErr
	}
	return resp, nil
}
