package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func newHandlerRequest(method, target, body, userID string) *http.Request {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	ctx := context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}})
	return req.WithContext(ctx)
}

func TestRequestHistorySyncGuardsUnpairedClient(t *testing.T) {
	userID := "user-history-unpaired"
	client := &whatsmeow.Client{Store: &store.Device{}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	s := &server{}
	req := newHandlerRequest(http.MethodGet, "/history/sync", "", userID)
	w := httptest.NewRecorder()
	s.RequestHistorySync()(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", w.Code)
	}
	if !strings.Contains(w.Body.String(), "not logged in") {
		t.Fatalf("body = %s; want not logged in", w.Body.String())
	}

	clientManager.DeleteWhatsmeowClient(userID)
	req = newHandlerRequest(http.MethodGet, "/history/sync", "", userID)
	w = httptest.NewRecorder()
	s.RequestHistorySync()(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status sem sessão = %d; want 500", w.Code)
	}
	if !strings.Contains(w.Body.String(), "no session") {
		t.Fatalf("body sem sessão = %s; want no session", w.Body.String())
	}
}

func TestRequestHistorySyncClonesCacheAndTargetsOwn(t *testing.T) {
	userID := "user-history-target"
	own := types.NewJID("5511", types.DefaultUserServer)
	client := &whatsmeow.Client{Store: &store.Device{ID: &own}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	cachedChat := types.NewJID("5512", types.DefaultUserServer)
	cachedTime := time.Unix(1700000000, 0)
	lastMessageCache.Set(userID, &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: cachedChat, IsFromMe: true},
		ID:            "cached-id",
		Timestamp:     cachedTime,
	}, cache.DefaultExpiration)
	t.Cleanup(func() { lastMessageCache.Delete(userID) })

	rec := &peerSendRecorder{}
	rec.install(t)

	s := &server{}
	target := "/history/sync?chat_jid=5513@s.whatsapp.net&oldest_msg_id=query-id&oldest_msg_from_me=false&oldest_msg_timestamp=1700000000000"
	req := newHandlerRequest(http.MethodGet, target, "", userID)
	w := httptest.NewRecorder()
	s.RequestHistorySync()(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d; want 1", len(calls))
	}
	if calls[0].to != own.ToNonAD() {
		t.Fatalf("peer target = %s; want %s", calls[0].to, own.ToNonAD())
	}
	if len(calls[0].extra) != 1 || !calls[0].extra[0].Peer {
		t.Fatalf("extra = %+v; want Peer=true", calls[0].extra)
	}

	cachedInfo, found := lastMessageCache.Get(userID)
	if !found {
		t.Fatal("cache foi apagado")
	}
	info, ok := cachedInfo.(*types.MessageInfo)
	if !ok || info == nil {
		t.Fatalf("cache type = %T; want *types.MessageInfo", cachedInfo)
	}
	if info.ID != "cached-id" || info.Chat != cachedChat || !info.IsFromMe || !info.Timestamp.Equal(cachedTime) {
		t.Fatalf("cache mutado: %+v", *info)
	}
	if !strings.Contains(w.Body.String(), "query-id") {
		t.Fatalf("response não reflete a query: %s", w.Body.String())
	}
}

func TestRequestUnavailableMessageTargetsOwnPrimaryJID(t *testing.T) {
	userID := "user-unavailable-target"
	own := types.NewJID("5511", types.DefaultUserServer)
	client := &whatsmeow.Client{Store: &store.Device{ID: &own}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	rec := &peerSendRecorder{}
	rec.install(t)

	s := &server{}
	body := `{"chat":"5512@s.whatsapp.net","sender":"5513@s.whatsapp.net","id":"msg-1"}`
	req := newHandlerRequest(http.MethodPost, "/chat/request-unavailable-message", body, userID)
	w := httptest.NewRecorder()
	s.RequestUnavailableMessage()(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body=%s)", w.Code, w.Body.String())
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("calls = %d; want 1", len(calls))
	}
	if calls[0].to != own.ToNonAD() {
		t.Fatalf("peer target = %s; want %s", calls[0].to, own.ToNonAD())
	}
	if len(calls[0].extra) != 1 || !calls[0].extra[0].Peer {
		t.Fatalf("extra = %+v; want Peer=true", calls[0].extra)
	}
	if !strings.Contains(w.Body.String(), `"request_id":"req-1"`) {
		t.Fatalf("body = %s; want request_id", w.Body.String())
	}
}

func TestRequestUnavailableMessageRejectsNewsletter(t *testing.T) {
	userID := "user-unavailable-newsletter"
	own := types.NewJID("5511", types.DefaultUserServer)
	client := &whatsmeow.Client{Store: &store.Device{ID: &own}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	rec := &peerSendRecorder{respond: func(int) (whatsmeow.SendResponse, error) {
		t.Errorf("envio inesperado para newsletter")
		return whatsmeow.SendResponse{}, nil
	}}
	rec.install(t)

	s := &server{}
	body := `{"chat":"123@newsletter","sender":"5513@s.whatsapp.net","id":"msg-1"}`
	req := newHandlerRequest(http.MethodPost, "/chat/request-unavailable-message", body, userID)
	w := httptest.NewRecorder()
	s.RequestUnavailableMessage()(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400", w.Code)
	}
	if got := len(rec.snapshot()); got != 0 {
		t.Fatalf("sends = %d; want 0", got)
	}
}
