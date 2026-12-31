package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeNotifications struct {
	calls []string
	err   error
}

func (f *fakeNotifications) Settle(_ context.Context, eventKey string, arrived bool) error {
	f.calls = append(f.calls, fmt.Sprintf("%s %t", eventKey, arrived))
	return f.err
}

func TestSettleNotificationNeedsAnExplicitAnswer(t *testing.T) {
	service := &fakeNotifications{}
	server := &Server{deps: Dependencies{Notifications: service}}
	post := func(body string) int {
		response := httptest.NewRecorder()
		server.handleSettleNotification(response, httptest.NewRequest(http.MethodPost, "/notifications/settle", strings.NewReader(body)))
		return response.Code
	}
	for _, body := range []string{``, `{}`, `{"event_key":"k"}`, `{"arrived":true}`} {
		if code := post(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	if len(service.calls) != 0 {
		t.Fatalf("settled without an answer: %q", service.calls)
	}
	if code := post(`{"event_key":"contained:a:X","arrived":false}`); code != http.StatusOK || len(service.calls) != 1 || service.calls[0] != "contained:a:X false" {
		t.Fatalf("%d %q", code, service.calls)
	}
	service.err = errors.New("it is DELIVERED")
	if code := post(`{"event_key":"k","arrived":true}`); code != http.StatusConflict {
		t.Fatalf("refused settlement: %d", code)
	}
}
