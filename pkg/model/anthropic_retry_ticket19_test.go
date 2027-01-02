package model

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"

	anthropicsdk "github.com/anthropics/anthropic-sdk-go"
)

// TestIsAnthropicStatusRetryable 票 19 / #100：4xx 仅 408/429 可重试；
// 400/401/403/404/422 不重试；5xx 可重试；与 openai 矩阵一致。
func TestIsAnthropicStatusRetryable(t *testing.T) {
	cases := []struct {
		code int
		want bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
	}
	for _, tc := range cases {
		if got := isAnthropicStatusRetryable(tc.code); got != tc.want {
			t.Errorf("status %d: got %v want %v", tc.code, got, tc.want)
		}
		if got := isOpenAIStatusRetryable(tc.code); got != tc.want {
			t.Errorf("openai matrix mismatch at %d: anthropic=%v openai=%v", tc.code, tc.want, got)
		}
	}
}

// TestIsRetryableAnthropicErrorMatrix 票 19 / #100 端到端：anthropicsdk.Error
// 包装的状态码走新矩阵；未知错误默认 false；网络错误仍可重试。
func TestIsRetryableAnthropicErrorMatrix(t *testing.T) {
	mk := func(code int) *anthropicsdk.Error {
		return &anthropicsdk.Error{StatusCode: code}
	}
	for _, code := range []int{400, 403, 404, 422} {
		if isRetryable(mk(code)) {
			t.Errorf("permanent %d must not retry", code)
		}
	}
	for _, code := range []int{408, 429, 500, 503} {
		if !isRetryable(mk(code)) {
			t.Errorf("transient %d must retry", code)
		}
	}
	if isRetryable(errors.New("totally unknown error")) {
		t.Error("unknown error type must default to false")
	}
	if isRetryable(context.Canceled) {
		t.Error("canceled context must not retry")
	}
	var timeoutErr net.Error = &netTimeoutStub{}
	if !isRetryable(fmt.Errorf("wrap: %w", timeoutErr)) {
		t.Error("network timeout must retry")
	}
}

type netTimeoutStub struct{}

func (netTimeoutStub) Error() string   { return "i/o timeout" }
func (netTimeoutStub) Timeout() bool   { return true }
func (netTimeoutStub) Temporary() bool { return false }
