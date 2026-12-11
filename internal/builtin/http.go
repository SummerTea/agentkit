package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPOptions configures the allowlisted, SSRF-hardened HTTP probing tools.
type HTTPOptions struct {
	AllowedHosts     []string
	AllowPrivateIPs  bool
	AllowMethods     []string
	RequireConfirm   *bool
	Timeout          time.Duration
	MaxResponseBytes int
	DefaultHeaders   map[string]string
}

func (o *HTTPOptions) applyDefaults() {
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.MaxResponseBytes <= 0 {
		o.MaxResponseBytes = 32 * 1024
	}
}

func (o HTTPOptions) mutationRequiresConfirm() bool {
	if o.RequireConfirm == nil {
		return true
	}
	return *o.RequireConfirm
}

func (o HTTPOptions) mutatingMethods() []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range o.AllowMethods {
		up := strings.ToUpper(strings.TrimSpace(m))
		switch up {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if !seen[up] {
				seen[up] = true
				out = append(out, up)
			}
		}
	}
	return out
}

// HTTPTools returns read-only http_get (always) and optional mutating http_request when AllowMethods enables writes.
func HTTPTools(opts HTTPOptions) []ToolSpec {
	opts.applyDefaults()
	tools := []ToolSpec{HTTPGetTool(opts)}
	if len(opts.mutatingMethods()) > 0 {
		tools = append(tools, HTTPRequestTool(opts))
	}
	return tools
}

// HTTPGetTool returns the read-only http_get probe tool restricted to GET/HEAD against AllowedHosts.
func HTTPGetTool(opts HTTPOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "http_get",
		ToolDesc:     fmt.Sprintf("Send a read-only HTTP GET or HEAD probe to an allowlisted host (%s).", formatAllowedHosts(opts.AllowedHosts)),
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"url": {"type": "string", "description": "Target http:// or https:// URL matching an allowed host"},
				"method": {"type": "string", "enum": ["GET", "HEAD"], "description": "Optional HTTP method (defaults to GET)"},
				"headers": {"type": "object", "description": "Optional extra HTTP headers map"}
			},
			"required": ["url"]
		}`),
		Handler: func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var in struct {
				URL     string            `json:"url"`
				Method  string            `json:"method"`
				Headers map[string]string `json:"headers"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return "", err
			}
			method := strings.ToUpper(strings.TrimSpace(in.Method))
			if method == "" {
				method = http.MethodGet
			}
			if method != http.MethodGet && method != http.MethodHead {
				return "", fmt.Errorf("http_get: method %q is not allowed (only GET, HEAD)", method)
			}
			return executeAllowlistedHTTP(ctx, opts, method, in.URL, in.Headers, "")
		},
	}
}

// HTTPRequestTool returns a mutating HTTP request tool restricted to AllowedHosts and AllowMethods.
func HTTPRequestTool(opts HTTPOptions) ToolSpec {
	opts.applyDefaults()
	methods := opts.mutatingMethods()
	return &FuncTool{
		ToolName:     "http_request",
		ToolDesc:     fmt.Sprintf("Send an HTTP mutation request (%s) to an allowlisted host (%s).", strings.Join(methods, ", "), formatAllowedHosts(opts.AllowedHosts)),
		IsReadOnly:   false,
		NeedsConfirm: opts.mutationRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"url":    {Type: "string", Description: "Target http:// or https:// URL matching an allowed host"},
			"method": {Type: "string", Enum: methods, Description: "Allowed HTTP mutation method"},
			"body":   {Type: "string", Description: "Optional UTF-8 request body payload (e.g. JSON)"},
		}, "url", "method"),
		Handler: func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var in struct {
				URL     string            `json:"url"`
				Method  string            `json:"method"`
				Headers map[string]string `json:"headers"`
				Body    string            `json:"body"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return "", err
			}
			method := strings.ToUpper(strings.TrimSpace(in.Method))
			allowed := false
			for _, m := range methods {
				if m == method {
					allowed = true
					break
				}
			}
			if !allowed {
				return "", fmt.Errorf("http_request: method %q is not in AllowMethods (%s)", method, strings.Join(methods, ", "))
			}
			return executeAllowlistedHTTP(ctx, opts, method, in.URL, in.Headers, in.Body)
		},
	}
}

func formatAllowedHosts(hosts []string) string {
	var clean []string
	for _, h := range hosts {
		if t := strings.TrimSpace(h); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) == 0 {
		return "none configured"
	}
	return strings.Join(clean, ", ")
}

func executeAllowlistedHTTP(ctx context.Context, opts HTTPOptions, method, rawURL string, reqHeaders map[string]string, body string) (string, error) {
	u, err := validateHTTPTargetURL(rawURL, opts.AllowedHosts)
	if err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	var bodyReader io.Reader
	if body != "" && method != http.MethodGet && method != http.MethodHead {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bodyReader)
	if err != nil {
		return "", fmt.Errorf("http tool: build request: %w", err)
	}
	for k, v := range opts.DefaultHeaders {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
	for k, v := range reqHeaders {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}

	dialer := &net.Dialer{Timeout: opts.Timeout}
	transport := &http.Transport{
		Proxy: nil, // ignore ambient proxy env to enforce IP/SSRF check cleanly
		DialContext: func(dCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("http tool: invalid address %q: %w", addr, err)
			}
			ips, err := resolveAndValidateIPs(dCtx, host, opts.AllowPrivateIPs)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, derr := dialer.DialContext(dCtx, network, net.JoinHostPort(ip.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("http tool: no reachable IP for %s", host)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   opts.Timeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("http tool: stopped after 5 redirects")
			}
			if _, rerr := validateHTTPTargetURL(r.URL.String(), opts.AllowedHosts); rerr != nil {
				return fmt.Errorf("http tool: redirect blocked: %w", rerr)
			}
			if len(via) > 0 && (!strings.EqualFold(r.URL.Host, via[0].URL.Host) || (strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(r.URL.Scheme, "https"))) {
				for k := range opts.DefaultHeaders {
					if trimmed := strings.TrimSpace(k); trimmed != "" {
						r.Header.Del(trimmed)
					}
				}
			}
			return nil
		},
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, int64(opts.MaxResponseBytes)+1))
	if err != nil {
		return "", fmt.Errorf("http tool: read response: %w", err)
	}
	durMs := time.Since(start).Milliseconds()

	truncated := false
	respStr := string(rawBody)
	if len(rawBody) > opts.MaxResponseBytes {
		respStr = TruncateUTF8(respStr, opts.MaxResponseBytes)
		truncated = true
	}

	respHeaders := make(map[string]string)
	for _, key := range []string{"Content-Type", "Content-Length", "Location", "X-Request-Id", "X-Trace-Id"} {
		if val := resp.Header.Get(key); val != "" {
			respHeaders[key] = val
		}
	}

	out, mErr := json.Marshal(map[string]any{
		"status_code": resp.StatusCode,
		"method":      method,
		"final_url":   resp.Request.URL.String(),
		"duration_ms": durMs,
		"truncated":   truncated,
		"headers":     respHeaders,
		"body":        respStr,
	})
	return string(out), mErr
}

func validateHTTPTargetURL(rawURL string, allowedHosts []string) (*url.URL, error) {
	if len(allowedHosts) == 0 {
		return nil, errors.New("http tool: AllowedHosts is empty (fail-closed)")
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("http tool: url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("http tool: invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("http tool: unsupported scheme %q (only http, https)", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, errors.New("http tool: missing host in url")
	}
	if isCloudMetadataHostOrIP(host, net.ParseIP(host)) {
		return nil, fmt.Errorf("http tool: host %q is blocked metadata endpoint", host)
	}
	if !matchesHostAllowlist(host, strings.ToLower(u.Host), allowedHosts) {
		return nil, fmt.Errorf("http tool: host %q is not in AllowedHosts", u.Host)
	}
	return u, nil
}

func matchesHostAllowlist(hostname, hostPort string, allowed []string) bool {
	for _, raw := range allowed {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == hostPort || p == hostname {
			return true
		}
		if strings.HasPrefix(p, "*.") {
			suffix := p[1:] // ".example.com"
			if strings.HasSuffix(hostname, suffix) && len(hostname) > len(suffix) {
				return true
			}
		}
	}
	return false
}

func resolveAndValidateIPs(ctx context.Context, host string, allowPrivate bool) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip, allowPrivate) {
			return nil, fmt.Errorf("http tool: target IP %s blocked by SSRF policy", ip.String())
		}
		return []net.IP{ip}, nil
	}
	if isCloudMetadataHostOrIP(strings.ToLower(host), nil) {
		return nil, fmt.Errorf("http tool: host %q is blocked metadata endpoint", host)
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("http tool: resolve host %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("http tool: host %q resolved to zero addresses", host)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if isBlockedIP(a.IP, allowPrivate) {
			return nil, fmt.Errorf("http tool: resolved IP %s for %q blocked by SSRF policy", a.IP.String(), host)
		}
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func isCloudMetadataHostOrIP(lowerHost string, ip net.IP) bool {
	switch lowerHost {
	case "metadata.google.internal", "metadata", "metadata.goog", "169.254.169.254", "169.254.170.2", "100.100.100.200", "fd00:ec2::254":
		return true
	}
	if ip != nil {
		s := ip.String()
		if s == "169.254.169.254" || s == "169.254.170.2" || s == "100.100.100.200" || s == "fd00:ec2::254" {
			return true
		}
	}
	return false
}

func isBlockedIP(ip net.IP, allowPrivate bool) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if isCloudMetadataHostOrIP("", ip) {
		return true
	}
	if !allowPrivate {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return true
		}
	}
	return false
}
