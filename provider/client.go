package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	defaultBaseURL        = "https://watchlo.tv"
	defaultRequestTimeout = 60 * time.Second
	maxResponseBytes      = 64 << 20
	maxRateLimitWait      = 10 * time.Second
)

// apiClient calls Watchlo's v1 API with one profile's bearer token.
type apiClient struct {
	baseURL string
	token   string
	http    *http.Client
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

// statusError is a non-2xx Watchlo response. message is Watchlo's own error
// text, which never carries the token.
type statusError struct {
	status     int
	message    string
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("watchlo returned %d: %s", e.status, e.message)
	}
	return fmt.Sprintf("watchlo returned %d", e.status)
}

func (c *apiClient) get(ctx context.Context, path string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, query, nil, out)
}

func (c *apiClient) send(ctx context.Context, method, path string, payload, out any) error {
	return c.do(ctx, method, path, nil, payload, out)
}

// do sends one request. A 429 is waited out once when Watchlo asks for a
// short pause and the call's deadline allows it.
func (c *apiClient) do(ctx context.Context, method, path string, query url.Values, payload, out any) error {
	var body []byte
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode watchlo request: %w", err)
		}
		body = encoded
	}
	err := c.once(ctx, method, path, query, body, out)
	var status *statusError
	if errors.As(err, &status) && status.status == http.StatusTooManyRequests &&
		status.retryAfter > 0 && status.retryAfter <= maxRateLimitWait && fitsDeadline(ctx, status.retryAfter) {
		if sleepErr := c.sleep(ctx, status.retryAfter); sleepErr != nil {
			return err
		}
		return c.once(ctx, method, path, query, body, out)
	}
	return err
}

func (c *apiClient) once(ctx context.Context, method, path string, query url.Values, body []byte, out any) error {
	target := c.baseURL + "/api/v1" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return fmt.Errorf("build watchlo request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "silo-plugin-watchprovider-watchlo")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// The URL holds no secret, but strip it anyway so a proxy error
		// cannot echo the Authorization header back into a log.
		return fmt.Errorf("watchlo %s %s: %w", method, path, unwrapURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read watchlo response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		statusErr := &statusError{status: resp.StatusCode}
		var envelope struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &envelope) == nil {
			statusErr.message = safeText(envelope.Error, c.token)
		}
		statusErr.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), c.now())
		return statusErr
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode watchlo response: %w", err)
	}
	return nil
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// safeText trims provider text to a short line and removes the token, so it
// can go into a fault's safe_message.
func safeText(text, token string) string {
	text = strings.TrimSpace(text)
	if token != "" {
		text = strings.ReplaceAll(text, token, "[redacted]")
	}
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}

func fitsDeadline(ctx context.Context, wait time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > wait+5*time.Second
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// faultFor maps a request error to a Silo fault. 401 and 403 affect every
// request of the connection.
func faultFor(err error) *pluginv1.WatchSyncFault {
	var status *statusError
	if !errors.As(err, &status) {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return temporaryFault("Watchlo did not answer in time")
		}
		return temporaryFault("Watchlo could not be reached")
	}
	switch {
	case status.status == http.StatusUnauthorized:
		return invalidCredentialFault("Watchlo rejected the API token; create a new token and reconnect Watchlo")
	case status.status == http.StatusForbidden:
		return permissionDeniedFault("The Watchlo API token is missing a permission this sync needs; create a new token and reconnect Watchlo")
	case status.status == http.StatusTooManyRequests:
		fault := &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
			SafeMessage: "Watchlo is rate limiting requests",
		}
		if status.retryAfter > 0 {
			fault.RetryAfter = durationpb.New(status.retryAfter)
		}
		return fault
	case status.status >= 500:
		return temporaryFault(fmt.Sprintf("Watchlo returned an error (%d)", status.status))
	case status.status == http.StatusNotFound:
		return permanentFault(firstNonEmpty(status.message, "Watchlo could not find this title"))
	default:
		return invalidRequestFault(firstNonEmpty(status.message, fmt.Sprintf("Watchlo refused the request (%d)", status.status)))
	}
}

// connectionWide reports whether a fault affects every request of the
// connection, so it ends the call instead of failing one event.
func connectionWide(fault *pluginv1.WatchSyncFault) bool {
	switch fault.GetCode() {
	case pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED,
		pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED:
		return true
	}
	return false
}
