package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestParseGroupMemberAddMode(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		allowEmpty bool
		want       types.GroupMemberAddMode
		wantOK     bool
	}{
		{name: "admin only", mode: "admin_add", want: types.GroupMemberAddModeAdmin, wantOK: true},
		{name: "all members", mode: "all_member_add", want: types.GroupMemberAddModeAllMember, wantOK: true},
		{name: "empty allowed on create", mode: "", allowEmpty: true, want: "", wantOK: true},
		{name: "empty rejected on update", mode: "", allowEmpty: false, want: "", wantOK: false},
		{name: "unknown value", mode: "admins", allowEmpty: true, want: "", wantOK: false},
		{name: "case sensitive", mode: "ADMIN_ADD", allowEmpty: true, want: "", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseGroupMemberAddMode(tt.mode, tt.allowEmpty)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("parseGroupMemberAddMode(%q, %v) = (%q, %v), want (%q, %v)",
					tt.mode, tt.allowEmpty, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestParseJIDEmptyDoesNotPanic(t *testing.T) {
	if _, ok := parseJID(""); ok {
		t.Fatal("parseJID(\"\") = ok, want false")
	}
}

func TestUpdateGroupParticipantsOutcome(t *testing.T) {
	successJID := types.NewJID("5511", types.DefaultUserServer)
	pendingJID := types.NewJID("5512", types.DefaultUserServer)
	failedJID := types.NewJID("5513", types.DefaultUserServer)
	expiration := time.Unix(1700000000, 0)

	tests := []struct {
		name         string
		results      []types.GroupParticipant
		wantStatus   int
		wantSuccess  bool
		wantSummary  groupParticipantUpdateSummary
		wantStatuses []string
	}{
		{
			name:         "all confirmed",
			results:      []types.GroupParticipant{{JID: successJID}},
			wantStatus:   http.StatusOK,
			wantSuccess:  true,
			wantSummary:  groupParticipantUpdateSummary{Total: 1, Success: 1},
			wantStatuses: []string{groupParticipantStatusSuccess},
		},
		{
			name: "pending invite is not success",
			results: []types.GroupParticipant{{
				JID:        pendingJID,
				Error:      403,
				AddRequest: &types.GroupParticipantAddRequest{Code: "abc", Expiration: expiration},
			}},
			wantStatus:   http.StatusMultiStatus,
			wantSuccess:  false,
			wantSummary:  groupParticipantUpdateSummary{Total: 1, Pending: 1},
			wantStatuses: []string{groupParticipantStatusPending},
		},
		{
			name:         "all rejected",
			results:      []types.GroupParticipant{{JID: failedJID, Error: 409}},
			wantStatus:   http.StatusInternalServerError,
			wantSuccess:  false,
			wantSummary:  groupParticipantUpdateSummary{Total: 1, Failed: 1},
			wantStatuses: []string{groupParticipantStatusFailed},
		},
		{
			name: "mixed result",
			results: []types.GroupParticipant{
				{JID: successJID},
				{JID: failedJID, Error: 403},
			},
			wantStatus:   http.StatusMultiStatus,
			wantSuccess:  false,
			wantSummary:  groupParticipantUpdateSummary{Total: 2, Success: 1, Failed: 1},
			wantStatuses: []string{groupParticipantStatusSuccess, groupParticipantStatusFailed},
		},
		{
			name:         "no results is not success",
			results:      nil,
			wantStatus:   http.StatusInternalServerError,
			wantSuccess:  false,
			wantSummary:  groupParticipantUpdateSummary{},
			wantStatuses: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outcome := buildGroupParticipantUpdateOutcome(tt.results)
			if outcome.Status != tt.wantStatus {
				t.Fatalf("status = %d, want %d", outcome.Status, tt.wantStatus)
			}
			if outcome.Success != tt.wantSuccess {
				t.Fatalf("success = %v, want %v", outcome.Success, tt.wantSuccess)
			}
			summary := outcome.Payload["Summary"].(groupParticipantUpdateSummary)
			if summary != tt.wantSummary {
				t.Fatalf("summary = %+v, want %+v", summary, tt.wantSummary)
			}
			participants := outcome.Payload["Participants"].([]groupParticipantUpdateResult)
			if len(participants) != len(tt.wantStatuses) {
				t.Fatalf("participants = %d, want %d", len(participants), len(tt.wantStatuses))
			}
			for i, want := range tt.wantStatuses {
				if participants[i].Status != want {
					t.Fatalf("participants[%d].Status = %q, want %q", i, participants[i].Status, want)
				}
			}
			if tt.wantSuccess && outcome.Error != "" {
				t.Fatalf("error = %q, want empty on success", outcome.Error)
			}
			if !tt.wantSuccess && outcome.Error == "" {
				t.Fatal("error is empty on failure")
			}
		})
	}
}

func TestUpdateGroupParticipantsPendingKeepsAddRequest(t *testing.T) {
	expiration := time.Unix(1700000000, 0)
	outcome := buildGroupParticipantUpdateOutcome([]types.GroupParticipant{{
		JID:        types.NewJID("5511", types.DefaultUserServer),
		Error:      403,
		AddRequest: &types.GroupParticipantAddRequest{Code: "invite-code", Expiration: expiration},
	}})

	participants := outcome.Payload["Participants"].([]groupParticipantUpdateResult)
	if len(participants) != 1 {
		t.Fatalf("participants = %d, want 1", len(participants))
	}
	if participants[0].AddRequest == nil {
		t.Fatal("AddRequest was dropped")
	}
	if participants[0].AddRequest.Code != "invite-code" {
		t.Fatalf("AddRequest.Code = %q, want invite-code", participants[0].AddRequest.Code)
	}
	if participants[0].ErrorDescription == "" {
		t.Fatal("ErrorDescription is empty")
	}
}

func TestRespondGroupParticipantUpdateEnvelope(t *testing.T) {
	outcome := buildGroupParticipantUpdateOutcome([]types.GroupParticipant{{
		JID:   types.NewJID("5511", types.DefaultUserServer),
		Error: 403,
	}})

	w := httptest.NewRecorder()
	s := &server{}
	s.respondGroupParticipantUpdate(w, outcome)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}

	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid response JSON: %v", err)
	}
	if body["success"] != false {
		t.Fatalf("success = %v, want false", body["success"])
	}
	if body["error"] == nil || body["error"] == "" {
		t.Fatal("error is missing from failure envelope")
	}
	if body["data"] == nil {
		t.Fatal("data is missing from failure envelope")
	}
}

func newGroupHandlerServer(t *testing.T, userID string) *server {
	t.Helper()
	client := &whatsmeow.Client{Store: &store.Device{}}
	clientManager.SetWhatsmeowClient(userID, client)
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
	return &server{}
}

func TestSetGroupMemberAddModeValidation(t *testing.T) {
	userID := "user-group-memberaddmode"
	s := newGroupHandlerServer(t, userID)

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "invalid mode",
			body: `{"GroupJID":"120363312246943103@g.us","Mode":"admins"}`,
			want: "invalid Mode in Payload",
		},
		{
			name: "missing group jid",
			body: `{"GroupJID":"","Mode":"admin_add"}`,
			want: "could not parse Group JID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newHandlerRequest(http.MethodPost, "/group/memberaddmode", tt.body, userID)
			w := httptest.NewRecorder()
			s.SetGroupMemberAddMode()(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.want) {
				t.Fatalf("body = %s, want %q", w.Body.String(), tt.want)
			}
		})
	}
}

func TestGetGroupRequestParticipantsValidation(t *testing.T) {
	userID := "user-group-requestparticipants"
	s := newGroupHandlerServer(t, userID)

	tests := []struct {
		name   string
		target string
		want   string
	}{
		{
			name:   "missing group jid",
			target: "/group/requestparticipants",
			want:   "missing groupJID parameter",
		},
		{
			name:   "invalid group jid",
			target: "/group/requestparticipants?groupJID=@",
			want:   "could not parse Group JID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newHandlerRequest(http.MethodGet, tt.target, "", userID)
			w := httptest.NewRecorder()
			s.GetGroupRequestParticipants()(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.want) {
				t.Fatalf("body = %s, want %q", w.Body.String(), tt.want)
			}
		})
	}
}

func TestUpdateGroupRequestParticipantsValidation(t *testing.T) {
	userID := "user-group-updaterequestparticipants"
	s := newGroupHandlerServer(t, userID)

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing phone",
			body: `{"GroupJID":"120363312246943103@g.us","Action":"approve"}`,
			want: "missing Phone in Payload",
		},
		{
			name: "invalid phone",
			body: `{"GroupJID":"120363312246943103@g.us","Phone":["@"],"Action":"approve"}`,
			want: "could not parse Phone",
		},
		{
			name: "invalid action",
			body: `{"GroupJID":"120363312246943103@g.us","Phone":["5511"],"Action":"foo"}`,
			want: "invalid Action in Payload",
		},
		{
			name: "missing action",
			body: `{"GroupJID":"120363312246943103@g.us","Phone":["5511"]}`,
			want: "missing Action in Payload",
		},
		{
			name: "invalid group jid",
			body: `{"GroupJID":"","Phone":["5511"],"Action":"approve"}`,
			want: "could not parse Group JID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newHandlerRequest(http.MethodPost, "/group/updaterequestparticipants", tt.body, userID)
			w := httptest.NewRecorder()
			s.UpdateGroupRequestParticipants()(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.want) {
				t.Fatalf("body = %s, want %q", w.Body.String(), tt.want)
			}
		})
	}
}

func TestSetGroupJoinApprovalModeValidation(t *testing.T) {
	userID := "user-group-joinapprovalmode"
	s := newGroupHandlerServer(t, userID)

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing group jid",
			body: `{"groupjid":"","mode":true}`,
			want: "could not parse Group JID",
		},
		{
			name: "invalid payload",
			body: `not-json`,
			want: "could not decode Payload",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newHandlerRequest(http.MethodPost, "/group/joinapprovalmode", tt.body, userID)
			w := httptest.NewRecorder()
			s.SetGroupJoinApprovalMode()(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tt.want) {
				t.Fatalf("body = %s, want %q", w.Body.String(), tt.want)
			}
		})
	}
}
