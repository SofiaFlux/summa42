package control

import (
	"context"
	"net/http"
	"strings"
)

// NotificationService records the Owner's answer about a notification whose
// arrival the Box cannot find out.
type NotificationService interface {
	Settle(ctx context.Context, eventKey string, arrived bool) error
}

// SettleNotificationRequest says whether the message is in the channel. The
// answer is required: a missing field must not read as "it is missing".
type SettleNotificationRequest struct {
	EventKey string `json:"event_key"`
	Arrived  *bool  `json:"arrived"`
}

func (s *Server) handleSettleNotification(w http.ResponseWriter, r *http.Request) {
	if s.deps.Notifications == nil {
		writeError(w, http.StatusServiceUnavailable, "notification control is not configured")
		return
	}
	var request SettleNotificationRequest
	if err := decodeBody(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(request.EventKey) == "" || request.Arrived == nil {
		writeError(w, http.StatusBadRequest, "event_key and arrived are required")
		return
	}
	if err := s.deps.Notifications.Settle(r.Context(), request.EventKey, *request.Arrived); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, request)
}

func (c *Client) SettleNotification(ctx context.Context, eventKey string, arrived bool) error {
	var result SettleNotificationRequest
	return c.doJSON(ctx, http.MethodPost, "/notifications/settle", SettleNotificationRequest{EventKey: eventKey, Arrived: &arrived}, &result, http.StatusOK)
}
