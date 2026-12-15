package deepseek

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status    int
		body      string
		want      error
		transient bool
	}{
		{400, `{"error":{"code":"context_length_exceeded","message":"private"}}`, ErrContextLength, false},
		{422, `{"error":{"message":"This model's maximum context length is 8192 tokens"}}`, ErrContextLength, false},
		{400, `{"error":{"message":"reasoning_content is required"}}`, ErrMissingReasoning, false},
		{401, `{"error":{"message":"private"}}`, nil, false},
		{400, `{"error":{"message":"invalid arguments"}}`, nil, false},
		{429, "private", nil, true}, {503, "private", nil, true},
		{200, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n", nil, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c, err := NewClient(server.URL, "fake-key", "fake", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Stream(t.Context(), nil, nil, StreamOptions{Thinking: "disabled"})
		server.Close()
		var tmp *TransientError
		if err == nil || strings.Contains(err.Error(), "private") || (tc.want != nil && !errors.Is(err, tc.want)) || errors.As(err, &tmp) != tc.transient || tmp != nil && tmp.RetryAfter != 2*time.Second || tc.want == nil && errors.Is(err, ErrContextLength) {
			t.Fatalf("status=%d err=%v", tc.status, err)
		}
	}
}
