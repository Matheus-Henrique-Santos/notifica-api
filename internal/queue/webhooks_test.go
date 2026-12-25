package queue

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// O erro do cliente HTTP traz a URL do receptor (pode ter token na query): o log não.
func TestWithoutURL(t *testing.T) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://127.0.0.1:1/hook?token=segredo", nil)
	_, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err == nil {
		t.Fatal("esperava erro de conexão")
	}
	if !strings.Contains(err.Error(), "segredo") {
		t.Fatalf("o erro original deveria ter a URL: %v", err)
	}
	if got := withoutURL(err).Error(); strings.Contains(got, "segredo") || strings.Contains(got, "127.0.0.1:1/hook") || !strings.HasPrefix(got, "Post") {
		t.Fatalf("withoutURL = %q", got)
	}
}
