package toolbuiltin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

func TestWebFetchPolicyDeniesHost(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	policy := sandbox.NewDomainAllowList("allowed.example")
	impl := NewWebFetchToolWithPolicy(policy)
	_, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err == nil {
		t.Fatal("host outside allowlist should be denied")
	}
	if hits != 0 {
		t.Fatalf("denied host must not be contacted, hits=%d", hits)
	}
}

func TestWebFetchPolicyAllowsHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>hello intranet</body></html>"))
	}))
	t.Cleanup(srv.Close)

	policy := sandbox.NewDomainAllowList(srv.URL)
	impl := NewWebFetchToolWithPolicy(policy)
	res, err := impl.Execute(context.Background(), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatalf("allowed host should pass: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success: %+v", res)
	}
}
