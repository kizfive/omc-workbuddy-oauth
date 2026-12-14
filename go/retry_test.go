package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

// TestResetHintReadsTheStatedInstant covers the two shapes WorkBuddy writes and
// what it must refuse to read: no offset, an instant already past, a wall clock
// no zone can hold, and a date so far out that it is a misread.
func TestResetHintReadsTheStatedInstant(t *testing.T) {
	now := time.Date(2026, 11, 9, 20, 0, 0, 0, beijingZone)
	tests := []struct {
		name    string
		message string
		want    int
	}{
		{
			name:    "english reset line",
			message: "usage exceeds frequency limit, your usage will reset at 2026-11-09 21:01:11 UTC+8",
			want:    3671,
		},
		{
			name:    "chinese reset line",
			message: "WorkBuddy is limiting this account: 2026-11-09 21:01:11 UTC+8 重置，您也可以切换其他模型继续使用。",
			want:    3671,
		},
		{
			name:    "half-hour offset",
			message: "will reset at 2026-11-09 18:31:11 UTC+5:30",
			want:    3671,
		},
		{
			name:    "negative offset",
			message: "will reset at 2026-11-09 08:01:11 UTC-5",
			want:    3671,
		},
		{
			name:    "no offset is no deadline",
			message: "your usage will reset at 2026-11-09 21:01:11",
			want:    0,
		},
		{
			name:    "already past",
			message: "your usage will reset at 2026-11-09 19:00:00 UTC+8",
			want:    0,
		},
		{
			name:    "impossible wall clock",
			message: "your usage will reset at 2026-11-09 21:61:11 UTC+8",
			want:    0,
		},
		{
			name:    "past the month bound",
			message: "your usage will reset at 2027-01-09 21:01:11 UTC+8",
			want:    0,
		},
		{
			name:    "no instant at all",
			message: "usage exceeds frequency limit",
			want:    0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resetHint(tc.message, now); got != tc.want {
				t.Fatalf("resetHint(%q) = %d, want %d", tc.message, got, tc.want)
			}
		})
	}
}

// TestClassifyCarriesTheResetAsRetryAfter pins the contract with CPA: a 429 whose
// message names when the allowance returns must say so in the error, because that
// number is the cooldown CPA applies to the model. Without it CPA cools from its
// own one-second backoff and the account is retried long before it is ready.
func TestClassifyCarriesTheResetAsRetryAfter(t *testing.T) {
	reset := time.Now().Add(90 * time.Minute).In(beijingZone).Format("2006-01-02 15:04:05")
	body, err := json.Marshal(map[string]any{
		"code": 14018,
		"msg":  "usage exceeds frequency limit, your usage will reset at " + reset + " UTC+8",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = upstreamResponse{credential: testAccount(t), status: http.StatusTooManyRequests}.httpFailure(body)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.Code != "rate_limited" || perr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("err = %#v", err)
	}
	if perr.RetryAfterSeconds < 60*89 || perr.RetryAfterSeconds > 60*91 {
		t.Fatalf("RetryAfterSeconds = %d, want about 90 minutes", perr.RetryAfterSeconds)
	}
}

// TestRetryHintPrefersTheHeader pins which statement wins: a Retry-After WorkBuddy
// sends is machine-stated, so it outranks the instant the message carries.
func TestRetryHintPrefersTheHeader(t *testing.T) {
	now := time.Date(2026, 11, 9, 20, 0, 0, 0, beijingZone)
	message := "your usage will reset at 2026-11-09 21:01:11 UTC+8"
	if got := retryHint(http.Header{"Retry-After": {"45"}}, message, now); got != 45 {
		t.Fatalf("delta seconds = %d, want 45", got)
	}
	at := now.Add(30 * time.Minute).UTC().Format(http.TimeFormat)
	if got := retryHint(http.Header{"Retry-After": {at}}, message, now); got != 1800 {
		t.Fatalf("http date = %d, want 1800", got)
	}
	if got := retryHint(nil, message, now); got != 3671 {
		t.Fatalf("message instant = %d, want 3671", got)
	}
	if got := retryHint(http.Header{"Retry-After": {"soon"}}, message, now); got != 3671 {
		t.Fatalf("unreadable header = %d, want the message instant", got)
	}
}

// TestClassifyLeavesAnUnstatedResetAlone is the other half of the contract: a 429
// that names no instant still reaches CPA as one, and invents no deadline.
func TestClassifyLeavesAnUnstatedResetAlone(t *testing.T) {
	body, err := json.Marshal(map[string]any{"code": 14018, "msg": "usage exceeds frequency limit"})
	if err != nil {
		t.Fatal(err)
	}
	err = upstreamResponse{credential: testAccount(t), status: http.StatusTooManyRequests}.httpFailure(body)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) || perr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("err = %#v", err)
	}
	if perr.RetryAfterSeconds != 0 {
		t.Fatalf("RetryAfterSeconds = %d, want none", perr.RetryAfterSeconds)
	}
}

// TestFrequencyLimitStaysModelScoped pins the scope of WorkBuddy's 14018: the
// refusal names an instant for this model and tells the user another model still
// works, so the whole credential must stay in rotation.
func TestFrequencyLimitStaysModelScoped(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"code": 14018,
		"msg":  "usage exceeds frequency limit, your usage will reset at 2026-11-09 21:01:11 UTC+8",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = upstreamResponse{credential: testAccount(t), status: http.StatusTooManyRequests}.httpFailure(body)
	var perr *pluginabi.Error
	if !errors.As(err, &perr) {
		t.Fatalf("err = %#v", err)
	}
	if perr.CredentialScoped {
		t.Fatalf("CredentialScoped = true, want this model only")
	}
}

// testAccount is the credential a classification test reports against.
func testAccount(t *testing.T) credential {
	t.Helper()
	c, err := readCredential(testCredential(siteWorkBuddy))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWorkBuddyErrorScopes(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
		scope  string
	}{
		{`{"code":"11128","msg":"first message is not system prompt"}`, 400, "request_scoped"},
		{`{"code":11128,"msg":"unknown refusal"}`, 403, "forbidden"},
		{`{"code":11128}`, 403, "forbidden"},
		{`{"error":{"internal_code":11128,"message":"First message is not system prompt."}}`, 400, "request_scoped"},
		{`{"code":11140,"msg":"account restricted"}`, 403, "restricted"},
		{`{"error":{"code":"400001","internal_code":"11159","message":"invalid signature"}}`, 400, "request_scoped"},
		{`{"code":11133,"msg":"Invalid request parameters"}`, 400, "request_scoped"},
		{`{"code":11133,"error":{"internal_code":11159,"message":"invalid signature"}}`, 400, "request_scoped"},
	} {
		err := upstreamResponse{credential: testAccount(t), status: 200}.httpFailure([]byte(tc.body))
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != tc.scope || detail.HTTPStatus != tc.status || detail.CredentialScoped != (tc.scope == "restricted") || detail.Retryable {
			t.Errorf("%s: %#v", tc.body, err)
			continue
		}
		if strings.Contains(tc.body, "11159") && !strings.Contains(detail.Message, "11159") {
			t.Error("missing signature code")
		}
	}
}

func TestWorkBuddyChannelRefusals(t *testing.T) {
	for _, tc := range []struct{ body, reason string }{
		{`{"code":11128,"msg":"Illegal API invocation from an unapproved channel","requestId":"trace-123"}`, "Illegal API invocation from an unapproved channel"},
		{`{"error":{"internal_code":11128,"message":"channel refused","request_id":"trace-123"}}`, "channel refused"},
		{`{"code":400,"error":{"code":11128,"message":"channel refused","request_id":"trace-123"}}`, "channel refused"},
		{`{"code":11128,"error":{"code":"invalid_request","message":"channel refused","request_id":"trace-123"}}`, "channel refused"},
		{`{"error":{"data":{"code":11128,"msg":"channel refused","requestId":"trace-123"}}}`, "channel refused"},
	} {
		err := upstreamResponse{credential: credential{Site: siteWorkBuddy}, status: 400}.httpFailure([]byte(tc.body))
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != "forbidden" || detail.HTTPStatus != http.StatusForbidden || detail.CredentialScoped || detail.Retryable {
			t.Fatalf("unexpected routing for %s: %#v", tc.body, err)
		}
		for _, part := range []string{"11128", tc.reason, "trace-123", "HTTP 400"} {
			if !strings.Contains(detail.Message, part) || strings.Contains(detail.Message, "agent identity line") {
				t.Fatalf("unexpected refusal: %q", detail.Message)
			}
		}
	}
	for _, body := range []string{`{"code":11153,"msg":"not entitled"}`, `{"code":11158,"msg":"not entitled"}`, `{"msg":"forbidden","requestId":"11128"}`} {
		err := upstreamResponse{credential: credential{Site: siteWorkBuddy}, status: 403}.httpFailure([]byte(body))
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || detail.Code != "forbidden" || detail.HTTPStatus != http.StatusForbidden {
			t.Fatalf("unexpected entitlement mapping: %#v", err)
		}
	}
}

func TestNestedErrorMessageTakesPrecedenceOverOuterWrapper(t *testing.T) {
	resetPluginState()
	useTestAuthDir(t, t.TempDir())
	account := testAccount(t)

	// Outer generic "Bad Request" (top-level or error.message) must not mask inner 11128 payload message.
	for _, body := range []string{
		`{"code":400,"msg":"Bad Request","error":{"internal_code":11128,"message":"first message is not system prompt","request_id":"trace-1"}}`,
		`{"code":400,"msg":"Bad Request","error":{"data":{"code":11128,"msg":"first message is not system prompt","requestId":"trace-1"}}}`,
		`{"code":400,"msg":"Bad Request","error":{"message":"Bad Request","data":{"code":11128,"msg":"first message is not system prompt","requestId":"trace-1"}}}`,
	} {
		err := upstreamResponse{credential: account, status: http.StatusBadRequest}.httpFailure([]byte(body))
		var detail *pluginabi.Error
		if !errors.As(err, &detail) || !detail.IsRequestScoped() || detail.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("%s: got %#v, want 400 request_scoped", body, err)
		}
		if !strings.Contains(detail.Message, "first message is not system prompt") {
			t.Fatalf("%s: outer message masked inner detail: %q", body, detail.Message)
		}
	}

	// Outer generic "Too Many Requests" must not mask inner 14018 reset deadline.
	reset := time.Now().Add(90 * time.Minute).In(beijingZone).Format("2006-01-02 15:04:05")
	rateBody := `{"code":429,"msg":"Too Many Requests","error":{"code":14018,"message":"usage exceeds frequency limit, your usage will reset at ` + reset + ` UTC+8"}}`
	err := upstreamResponse{credential: account, status: http.StatusTooManyRequests}.httpFailure([]byte(rateBody))
	var rateErr *pluginabi.Error
	if !errors.As(err, &rateErr) || rateErr.Code != "rate_limited" || rateErr.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("rate limit: got %#v", err)
	}
	if rateErr.RetryAfterSeconds < 60*89 || rateErr.RetryAfterSeconds > 60*91 {
		t.Fatalf("RetryAfterSeconds = %d, want about 90 minutes (message=%q)", rateErr.RetryAfterSeconds, rateErr.Message)
	}

	// Outer generic "Bad Request" must not mask inner refusedModel wording.
	planBody := `{"code":400,"msg":"Bad Request","error":{"message":"model [gpt-6.1-sol] is not allowed for user type [personal_free_user]"}}`
	err = upstreamResponse{credential: account, status: http.StatusBadRequest}.httpFailure([]byte(planBody))
	var planErr *pluginabi.Error
	if !errors.As(err, &planErr) || planErr.Code != "unknown_model" || planErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("plan refusal: got %#v, want 400 unknown_model", err)
	}
	if !modelDenied(account, "gpt-6.1-sol") {
		t.Fatal("nested plan refusal did not record model denial")
	}
}

func TestClassifyStructuredStreamErrorsOnHTTP200(t *testing.T) {
	account := testAccount(t)
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
		wantSubstr string
	}{
		{
			name:       "invalid_request_error prompt too long",
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   pluginabi.ErrorCodeRequestScoped,
			wantSubstr: "longer than this model takes",
		},
		{
			name:       "invalid_request_error wrapped in HTTP 200 envelope",
			body:       `{"code":200,"msg":"OK","error":{"type":"invalid_request_error","message":"invalid tool schema"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   pluginabi.ErrorCodeRequestScoped,
			wantSubstr: "invalid tool schema",
		},
		{
			name:       "authentication_error",
			body:       `{"type":"error","error":{"type":"authentication_error","message":"invalid api key"}}`,
			wantStatus: http.StatusUnauthorized,
			wantCode:   "reauth_required",
			wantSubstr: "sign in again",
		},
		{
			name:       "permission_error",
			body:       `{"type":"error","error":{"type":"permission_error","message":"model access forbidden"}}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "forbidden",
			wantSubstr: "model access forbidden",
		},
		{
			name:       "rate_limit_error",
			body:       `{"type":"error","error":{"type":"rate_limit_error","message":"too many requests"}}`,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "rate_limited",
			wantSubstr: "too many requests",
		},
		{
			name:       "overloaded_error",
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"upstream overloaded"}}`,
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "upstream_error",
			wantSubstr: "upstream overloaded",
		},
		{
			name:       "authentication_error beats unknown error.code on 200",
			body:       `{"type":"error","error":{"type":"authentication_error","code":"invalid_api_key","message":"invalid api key"}}`,
			wantStatus: http.StatusUnauthorized,
			wantCode:   "reauth_required",
			wantSubstr: "sign in again",
		},
		{
			name:       "rate_limit_error beats unknown error.code on 200",
			body:       `{"code":200,"msg":"OK","error":{"type":"rate_limit_error","code":"throttled","message":"too many requests"}}`,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "rate_limited",
			wantSubstr: "too many requests",
		},
		{
			name:       "untyped prompt too long on 200",
			body:       `{"error":{"message":"prompt is too long"}}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
			wantSubstr: "longer than this model takes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := upstreamResponse{credential: account, status: http.StatusOK}.httpFailure([]byte(tc.body))
			var detail *pluginabi.Error
			if !errors.As(err, &detail) || detail.HTTPStatus != tc.wantStatus || detail.Code != tc.wantCode {
				t.Fatalf("got %#v, want status=%d code=%s", err, tc.wantStatus, tc.wantCode)
			}
			if tc.wantSubstr != "" && !strings.Contains(detail.Message, tc.wantSubstr) {
				t.Fatalf("message = %q, want substring %q", detail.Message, tc.wantSubstr)
			}
		})
	}
}

func TestStructuredErrorTypeDoesNotOverrideNon2xxHTTPStatus(t *testing.T) {
	account := testAccount(t)
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "401 with invalid_request_error stays 401 reauth_required",
			status:     http.StatusUnauthorized,
			body:       `{"error":{"type":"invalid_request_error","message":"invalid token"}}`,
			wantStatus: http.StatusUnauthorized,
			wantCode:   "reauth_required",
		},
		{
			name:       "403 with invalid_request_error stays 403 forbidden",
			status:     http.StatusForbidden,
			body:       `{"error":{"type":"invalid_request_error","message":"forbidden"}}`,
			wantStatus: http.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			name:       "429 with invalid_request_error stays 429 rate_limited",
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"type":"invalid_request_error","message":"rate limit hit"}}`,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "rate_limited",
		},
		{
			name:       "500 with invalid_request_error stays 502 upstream_error",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"type":"invalid_request_error","message":"backend boom"}}`,
			wantStatus: http.StatusBadGateway,
			wantCode:   "upstream_error",
		},
		{
			name:       "WorkBuddy 5-digit business code still overrides transport status",
			status:     http.StatusBadRequest,
			body:       `{"code":14018,"msg":"usage exceeds frequency limit"}`,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   "rate_limited",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := upstreamResponse{credential: account, status: tc.status}.httpFailure([]byte(tc.body))
			var detail *pluginabi.Error
			if !errors.As(err, &detail) || detail.HTTPStatus != tc.wantStatus || detail.Code != tc.wantCode {
				t.Fatalf("status=%d body=%s: got %#v, want status=%d code=%s", tc.status, tc.body, err, tc.wantStatus, tc.wantCode)
			}
		})
	}
}
