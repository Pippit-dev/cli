package common

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"github.com/Pippit-dev/pippit-cli/internal/adapter"
)

type Client interface {
	SendRequest(ctx context.Context, path string, body any, out any) error
	SendRequestWithHeaders(ctx context.Context, path string, body any, headers map[string]string, out any) error
	SendMultipartRequest(ctx context.Context, path string, fields map[string]string, file MultipartFile, out any) error
}

type RequestAuthorizer interface {
	Inject(ctx context.Context, req *http.Request) error
}

type MultipartFile struct {
	FieldName   string
	Path        string
	FileName    string
	ContentType string
}

type httpClient struct {
	baseURL    string
	httpClient *http.Client
	headers    http.Header
	authorizer RequestAuthorizer
	adapter    adapter.HTTPAdapter
}

func NewHTTPClient(baseURL string, timeout time.Duration, authorizer RequestAuthorizer) Client {
	return NewHTTPClientWithAdapter(baseURL, timeout, authorizer, adapter.Default{})
}

// NewHTTPClientWithAdapter injects policies for HTTP request authentication, transport wrapping, and sensitive header removal.
// The common client handles origin checks and redirect protection.
func NewHTTPClientWithAdapter(baseURL string, timeout time.Duration, authorizer RequestAuthorizer, policy adapter.HTTPAdapter) Client {
	return newHTTPClientWithAdapter(baseURL, timeout, authorizer, policy)
}

// NewNonRedirectingHTTPClient prevents one-time submission requests from being replayed on redirects.
func NewNonRedirectingHTTPClient(baseURL string, timeout time.Duration, authorizer RequestAuthorizer) Client {
	return NewNonRedirectingHTTPClientWithAdapter(baseURL, timeout, authorizer, adapter.Default{})
}

// NewNonRedirectingHTTPClientWithAdapter retains the request policy while rejecting all redirects.
func NewNonRedirectingHTTPClientWithAdapter(baseURL string, timeout time.Duration, authorizer RequestAuthorizer, policy adapter.HTTPAdapter) Client {
	client := newHTTPClientWithAdapter(baseURL, timeout, authorizer, policy)
	client.httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return fmt.Errorf("拒绝营销 API 重定向；请求未重试")
	}
	return client
}

func newHTTPClientWithAdapter(baseURL string, timeout time.Duration, authorizer RequestAuthorizer, policy adapter.HTTPAdapter) *httpClient {
	policy = adapter.HTTPOrDefault(policy)
	client := &httpClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		headers:    make(http.Header),
		authorizer: authorizer,
		adapter:    policy,
	}
	client.httpClient = &http.Client{
		Transport:     policy.WrapTransport(nil),
		Timeout:       timeout,
		CheckRedirect: client.checkRedirect,
	}
	return client
}

func (c *httpClient) SendRequest(ctx context.Context, path string, body any, out any) error {
	return c.SendRequestWithHeaders(ctx, path, body, nil, out)
}

func (c *httpClient) SendRequestWithHeaders(ctx context.Context, path string, body any, headers map[string]string, out any) error {
	var scopeErr error
	ctx, scopeErr = c.prepareSpaceRequest(ctx, path, body)
	if scopeErr != nil {
		return scopeErr
	}
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}

	reqURL, err := c.resolveURL(path, nil)
	if err != nil {
		return err
	}

	var reader io.Reader
	if body != nil {
		payload, err := sonic.Marshal(body)
		if err != nil {
			return fmt.Errorf("编码请求体失败: %w", err)
		}
		reader = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, reader)
	if err != nil {
		return fmt.Errorf("构造 %s 请求失败: %w", method, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if err := c.prepareRequest(ctx, req, headers); err != nil {
		return err
	}

	// If out is **http.Response, return the raw response for streaming (e.g. file download).
	if out != nil {
		if rv := reflect.ValueOf(out); rv.Kind() == reflect.Ptr && rv.Elem().Kind() == reflect.Ptr {
			if rv.Elem().Type().Elem() == reflect.TypeOf(http.Response{}) {
				resp, err := c.httpClient.Do(req)
				if err != nil {
					return fmt.Errorf("%s %s 请求失败: %w", method, reqURL, err)
				}
				if resp.StatusCode >= 400 {
					defer resp.Body.Close()
					return fmt.Errorf("%s %s 返回 HTTP %d", method, reqURL, resp.StatusCode)
				}
				rv.Elem().Set(reflect.ValueOf(resp))
				return nil
			}
		}
	}

	req.Header.Set("Accept", "application/json")

	return c.do(req, out)
}

func (c *httpClient) SendMultipartRequest(ctx context.Context, path string, fields map[string]string, file MultipartFile, out any) error {
	var scopeErr error
	ctx, scopeErr = c.prepareSpaceRequest(ctx, path, nil)
	if scopeErr != nil {
		return scopeErr
	}
	reqURL, err := c.resolveURL(path, nil)
	if err != nil {
		return err
	}
	if file.FieldName == "" {
		return fmt.Errorf("multipart 文件字段名不能为空")
	}
	if file.FileName == "" {
		file.FileName = filepath.Base(file.Path)
	}
	if file.ContentType == "" {
		file.ContentType = "application/octet-stream"
	}

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, pr)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return fmt.Errorf("构造 POST 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")

	if err := c.prepareRequest(ctx, req, nil); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}

	go func() {
		err := writeMultipartBody(writer, fields, file)
		closeErr := writer.Close()
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(closeErr)
	}()

	return c.do(req, out)
}

func writeMultipartBody(writer *multipart.Writer, fields map[string]string, file MultipartFile) error {
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			return err
		}
	}

	f, err := os.Open(file.Path)
	if err != nil {
		return fmt.Errorf("打开上传文件失败: %w", err)
	}
	defer f.Close()

	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, escapeQuotes(file.FieldName), escapeQuotes(file.FileName)))
	header.Set("Content-Type", file.ContentType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, f); err != nil {
		return fmt.Errorf("写入上传文件失败: %w", err)
	}
	return nil
}

var quotesReplacer = strings.NewReplacer("\\", "\\\\", `"`, `\"`)

func escapeQuotes(s string) string {
	return quotesReplacer.Replace(s)
}

func (c *httpClient) injectHeaders(req *http.Request, headers map[string]string) {
	for k, values := range c.headers {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("User-Agent", "Pippit-CLI/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
}

func (c *httpClient) prepareRequest(ctx context.Context, req *http.Request, headers map[string]string) error {
	isAPIOrigin, err := c.isBaseURLOrigin(req.URL)
	if err != nil {
		return err
	}

	c.injectHeaders(req, headers)
	// Rebuild the authentication header only for requests to the configured API origin; general request headers cannot override it.
	req.Header.Del("Authorization")
	req.Header.Del("X-Team-Id")
	if !isAPIOrigin {
		c.adapter.StripSensitiveHeaders(req)
		return nil
	}
	decision, err := c.adapter.PrepareAPIRequest(ctx, req)
	if err != nil {
		return err
	}
	// The selected space, like credentials, is rebuilt only for the API origin.
	if session := SpaceSession(ctx); session != nil {
		if err := session.CheckIdentity(ctx); err != nil {
			return err
		}
		req.Header.Del("X-Team-Id")
		if session.TeamID() != "0" {
			req.Header.Set("X-Team-Id", session.TeamID())
		}
	}
	switch decision {
	case adapter.AuthProvided:
		return nil
	case adapter.UseDefaultAuth:
	default:
		return fmt.Errorf("adapter 返回了无效认证策略: %d", decision)
	}
	if c.authorizer == nil {
		return fmt.Errorf("授权请求缺少认证器")
	}
	if err := c.authorizer.Inject(ctx, req); err != nil {
		return fmt.Errorf("写入认证请求头失败: %w", err)
	}
	return nil
}

func (c *httpClient) isBaseURLOrigin(target *url.URL) (bool, error) {
	if c.baseURL == "" {
		return false, nil
	}
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return false, fmt.Errorf("解析 base URL %q 失败", c.baseURL)
	}
	return sameOrigin(base, target), nil
}

func (c *httpClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("停止重定向：已达到 10 次上限")
	}
	trusted, err := c.isBaseURLOrigin(req.URL)
	if err != nil {
		return err
	}
	initialTrusted, err := c.isBaseURLOrigin(via[0].URL)
	if err != nil {
		return err
	}
	if initialTrusted && !trusted {
		// API requests may contain unreleased canvas data or upload metadata.
		// Stripping credentials is insufficient because Go can preserve the
		// method and body for 307/308 redirects. API calls have no valid reason
		// to leave the configured origin, so reject the redirect entirely.
		return fmt.Errorf("拒绝 Pippit API 跨域重定向到 %s", req.URL.Redacted())
	}
	if trusted {
		// net/http may rebuild redirect headers from the original request. Once a
		// chain has crossed an untrusted origin, never restore protected headers
		// even if a later hop points back at the API origin.
		for _, previous := range via {
			previousTrusted, err := c.isBaseURLOrigin(previous.URL)
			if err != nil {
				return err
			}
			if !previousTrusted {
				trusted = false
				break
			}
		}
	}
	if !trusted {
		req.Header.Del("Authorization")
		req.Header.Del("X-Team-Id")
		c.adapter.StripSensitiveHeaders(req)
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

type HTTPStatusError struct {
	Method     string
	URL        string
	StatusCode int
	Message    string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s %s 返回 HTTP %d: %s", e.Method, e.URL, e.StatusCode, e.Message)
}

func parseRetryAfterHeader(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func (c *httpClient) do(req *http.Request, out any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s 请求失败: %w", req.Method, req.URL.String(), err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("读取响应体失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &HTTPStatusError{
			Method:     req.Method,
			URL:        req.URL.String(),
			StatusCode: resp.StatusCode,
			Message:    msg,
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After")),
		}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := sonic.Unmarshal(data, out); err != nil {
		return fmt.Errorf("解析响应体失败: %w", err)
	}
	rememberSpaceResponse(req.Context(), data)
	return nil
}

func (c *httpClient) resolveURL(path string, query map[string]string) (string, error) {
	parsed, err := url.Parse(path)
	if err != nil {
		return "", fmt.Errorf("解析 URL 失败: %w", err)
	}
	if parsed.IsAbs() {
		if parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return "", fmt.Errorf("仅支持 http 或 https URL: %q", path)
		}
		return appendQuery(path, query)
	}
	if c.baseURL == "" {
		return "", fmt.Errorf("相对路径 %q 需要配置 base URL", path)
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return appendQuery(c.baseURL+path, query)
}

func appendQuery(raw string, query map[string]string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("解析 URL 失败: %w", err)
	}
	values := u.Query()
	for k, v := range query {
		values.Set(k, v)
	}
	u.RawQuery = values.Encode()
	return u.String(), nil
}
