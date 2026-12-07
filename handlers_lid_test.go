package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

type fakeLIDStore struct {
	pnForLID map[string]types.JID
	err      error
}

func (f *fakeLIDStore) PutManyLIDMappings(context.Context, []store.LIDMapping) error {
	return nil
}

func (f *fakeLIDStore) PutLIDMapping(context.Context, types.JID, types.JID) error {
	return nil
}

func (f *fakeLIDStore) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if f.err != nil {
		return types.JID{}, f.err
	}
	return f.pnForLID[lid.User], nil
}

func (f *fakeLIDStore) GetLIDForPN(context.Context, types.JID) (types.JID, error) {
	return types.JID{}, nil
}

func (f *fakeLIDStore) GetManyLIDsForPNs(context.Context, []types.JID) (map[types.JID]types.JID, error) {
	return nil, nil
}

type lidTestResponse struct {
	Code    int    `json:"code"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
	Data    struct {
		JID    string `json:"jid"`
		LID    string `json:"lid"`
		Source string `json:"source"`
	} `json:"data"`
}

func newLIDTestClient(t *testing.T, userID string, lids store.LIDStore) *server {
	t.Helper()
	clientManager.SetWhatsmeowClient(userID, &whatsmeow.Client{Store: &store.Device{LIDs: lids}})
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	return &server{}
}

func newLIDRequest(lid, userID string) *http.Request {
	req := newHandlerRequest(http.MethodGet, "/user/pn/"+lid, "", userID)
	if lid == "" {
		return req
	}
	return mux.SetURLVars(req, map[string]string{"lid": lid})
}

func decodeLIDResponse(t *testing.T, w *httptest.ResponseRecorder) lidTestResponse {
	t.Helper()
	var response lidTestResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("could not decode response %q: %v", w.Body.String(), err)
	}
	return response
}

func TestGetUserPNResolvesKnownLID(t *testing.T) {
	userID := "user-lid-known"
	lids := &fakeLIDStore{pnForLID: map[string]types.JID{
		"123456789": types.NewJID("5511999999999", types.DefaultUserServer),
	}}
	s := newLIDTestClient(t, userID, lids)

	for _, input := range []string{"123456789@lid", "123456789:7@lid"} {
		t.Run(input, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.GetUserPN()(w, newLIDRequest(input, userID))

			response := decodeLIDResponse(t, w)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; want 200 (body %s)", w.Code, w.Body.String())
			}
			if !response.Success {
				t.Fatal("expected success=true")
			}
			if response.Data.JID != "5511999999999@s.whatsapp.net" {
				t.Fatalf("jid = %q; want 5511999999999@s.whatsapp.net", response.Data.JID)
			}
			if response.Data.LID != "123456789@lid" {
				t.Fatalf("lid = %q; want 123456789@lid", response.Data.LID)
			}
			if response.Data.Source != "local" {
				t.Fatalf("source = %q; want local", response.Data.Source)
			}
		})
	}
}

func TestGetUserPNMissingMapping(t *testing.T) {
	userID := "user-lid-missing"
	s := newLIDTestClient(t, userID, &fakeLIDStore{})

	w := httptest.NewRecorder()
	s.GetUserPN()(w, newLIDRequest("987654321@lid", userID))

	response := decodeLIDResponse(t, w)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d; want 404 (body %s)", w.Code, w.Body.String())
	}
	if response.Success {
		t.Fatal("expected success=false")
	}
	if !strings.Contains(response.Error, "could not resolve phone-number JID for LID 987654321@lid") {
		t.Fatalf("error = %q; want clear unresolved message", response.Error)
	}
}

func TestGetUserPNInvalidInput(t *testing.T) {
	userID := "user-lid-invalid"
	s := newLIDTestClient(t, userID, &fakeLIDStore{})

	tests := []struct {
		name string
		lid  string
	}{
		{"missing parameter", ""},
		{"invalid jid", "123@"},
		{"multiple at signs", "123@s.whatsapp.net@evil"},
		{"phone number jid", "5511999999999@s.whatsapp.net"},
		{"bare phone number", "5511999999999"},
		{"group jid", "123@g.us"},
		{"invalid device", "123:abc@lid"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.GetUserPN()(w, newLIDRequest(tc.lid, userID))

			response := decodeLIDResponse(t, w)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d; want 400 (body %s)", w.Code, w.Body.String())
			}
			if response.Success {
				t.Fatal("expected success=false")
			}
		})
	}
}

func TestGetUserPNSessionAndStoreErrors(t *testing.T) {
	t.Run("no session", func(t *testing.T) {
		w := httptest.NewRecorder()
		(&server{}).GetUserPN()(w, newLIDRequest("123456789@lid", "user-lid-no-session"))

		response := decodeLIDResponse(t, w)
		if w.Code != http.StatusInternalServerError || !strings.Contains(response.Error, "no session") {
			t.Fatalf("status = %d, error = %q; want 500 no session", w.Code, response.Error)
		}
	})

	t.Run("store unavailable", func(t *testing.T) {
		userID := "user-lid-store-unavailable"
		clientManager.SetWhatsmeowClient(userID, &whatsmeow.Client{Store: &store.Device{}})
		t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

		w := httptest.NewRecorder()
		(&server{}).GetUserPN()(w, newLIDRequest("123456789@lid", userID))

		response := decodeLIDResponse(t, w)
		if w.Code != http.StatusInternalServerError || !strings.Contains(response.Error, "mapping store is not available") {
			t.Fatalf("status = %d, error = %q; want 500 store unavailable", w.Code, response.Error)
		}
	})

	t.Run("store error", func(t *testing.T) {
		userID := "user-lid-store-error"
		s := newLIDTestClient(t, userID, &fakeLIDStore{err: errors.New("database unavailable")})

		w := httptest.NewRecorder()
		s.GetUserPN()(w, newLIDRequest("123456789@lid", userID))

		response := decodeLIDResponse(t, w)
		if w.Code != http.StatusInternalServerError || !strings.Contains(response.Error, "database unavailable") {
			t.Fatalf("status = %d, error = %q; want 500 store error", w.Code, response.Error)
		}
	})
}
