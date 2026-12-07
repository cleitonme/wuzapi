package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	groupParticipantStatusSuccess = "success"
	groupParticipantStatusPending = "pending"
	groupParticipantStatusFailed  = "failed"
)

type groupParticipantAddRequest struct {
	Code       string    `json:"Code"`
	Expiration time.Time `json:"Expiration"`
}

type groupParticipantUpdateResult struct {
	JID              string                      `json:"JID"`
	PhoneNumber      string                      `json:"PhoneNumber,omitempty"`
	LID              string                      `json:"LID,omitempty"`
	Status           string                      `json:"Status"`
	Error            int                         `json:"Error,omitempty"`
	ErrorDescription string                      `json:"ErrorDescription,omitempty"`
	AddRequest       *groupParticipantAddRequest `json:"AddRequest,omitempty"`
}

type groupParticipantUpdateSummary struct {
	Total   int `json:"Total"`
	Success int `json:"Success"`
	Pending int `json:"Pending"`
	Failed  int `json:"Failed"`
}

type groupParticipantUpdateOutcome struct {
	Status  int
	Success bool
	Details string
	Error   string
	Payload map[string]interface{}
}

// parseGroupMemberAddMode validates a member add mode coming from a payload.
// An empty value is only accepted when allowEmpty is true, and means "not set".
func parseGroupMemberAddMode(mode string, allowEmpty bool) (types.GroupMemberAddMode, bool) {
	switch types.GroupMemberAddMode(mode) {
	case types.GroupMemberAddModeAdmin, types.GroupMemberAddModeAllMember:
		return types.GroupMemberAddMode(mode), true
	case "":
		return "", allowEmpty
	default:
		return "", false
	}
}

func optionalJIDString(jid types.JID) string {
	if jid.IsEmpty() {
		return ""
	}
	return jid.String()
}

func describeGroupParticipantError(code int) string {
	switch code {
	case 403:
		return "forbidden: privacy settings may prevent this change"
	case 404:
		return "participant is not a WhatsApp user"
	case 408:
		return "participant has not shared the required privacy token"
	case 409:
		return "participant is already in the requested state"
	case 410:
		return "participant is not in the group"
	case 500:
		return "WhatsApp server error"
	default:
		return fmt.Sprintf("WhatsApp rejected the change with error %d", code)
	}
}

func summarizeGroupParticipantUpdate(results []types.GroupParticipant) ([]groupParticipantUpdateResult, groupParticipantUpdateSummary) {
	participants := make([]groupParticipantUpdateResult, 0, len(results))
	var summary groupParticipantUpdateSummary

	for _, result := range results {
		item := groupParticipantUpdateResult{
			JID:         result.JID.String(),
			PhoneNumber: optionalJIDString(result.PhoneNumber),
			LID:         optionalJIDString(result.LID),
		}

		switch {
		case result.Error == 0:
			item.Status = groupParticipantStatusSuccess
			summary.Success++
		case result.AddRequest != nil:
			item.Status = groupParticipantStatusPending
			item.Error = result.Error
			item.ErrorDescription = describeGroupParticipantError(result.Error)
			item.AddRequest = &groupParticipantAddRequest{
				Code:       result.AddRequest.Code,
				Expiration: result.AddRequest.Expiration,
			}
			summary.Pending++
		default:
			item.Status = groupParticipantStatusFailed
			item.Error = result.Error
			item.ErrorDescription = describeGroupParticipantError(result.Error)
			summary.Failed++
		}

		participants = append(participants, item)
	}

	summary.Total = len(results)
	return participants, summary
}

// buildGroupParticipantUpdateOutcome converts the per-participant results returned
// by whatsmeow into an API response. WhatsApp reports individual failures in the
// result slice instead of returning a Go error, so the outcome must be derived
// from that slice to avoid reporting success when a participant was not updated.
func buildGroupParticipantUpdateOutcome(results []types.GroupParticipant) groupParticipantUpdateOutcome {
	participants, summary := summarizeGroupParticipantUpdate(results)
	outcome := groupParticipantUpdateOutcome{
		Payload: map[string]interface{}{
			"Participants": participants,
			"Summary":      summary,
		},
	}

	switch {
	case len(results) == 0:
		outcome.Status = http.StatusInternalServerError
		outcome.Success = false
		outcome.Details = "Group participants update was not confirmed by WhatsApp"
		outcome.Error = outcome.Details
	case summary.Success == summary.Total:
		outcome.Status = http.StatusOK
		outcome.Success = true
		outcome.Details = "Group Participants updated successfully"
	case summary.Success == 0 && summary.Failed > 0:
		outcome.Status = http.StatusInternalServerError
		outcome.Success = false
		outcome.Details = "Group participants update failed"
		outcome.Error = fmt.Sprintf("group participants update failed: %d of %d participant(s) were rejected by WhatsApp", summary.Failed, summary.Total)
	default:
		outcome.Status = http.StatusMultiStatus
		outcome.Success = false
		if summary.Success == 0 {
			outcome.Details = "Group participants update could not be completed"
		} else {
			outcome.Details = "Group participants update partially completed"
		}
		outcome.Error = fmt.Sprintf("group participants update not fully completed: %d succeeded, %d failed, %d pending", summary.Success, summary.Failed, summary.Pending)
	}

	outcome.Payload["Details"] = outcome.Details
	return outcome
}

func (s *server) respondGroupParticipantUpdate(w http.ResponseWriter, outcome groupParticipantUpdateOutcome) {
	envelope := map[string]interface{}{
		"code":    outcome.Status,
		"success": outcome.Success,
		"data":    outcome.Payload,
	}
	if !outcome.Success {
		envelope["error"] = outcome.Error
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(outcome.Status)
	if err := json.NewEncoder(w).Encode(envelope); err != nil {
		log.Error().Err(err).Msg("Failed to encode group participant update response")
	}
}

// GetGroupRequestParticipants lists the participants who have requested to join
// the group. Only meaningful when join approval mode is enabled for the group.
func (s *server) GetGroupRequestParticipants() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {

		txtid := r.Context().Value("userinfo").(Values).Get("Id")

		client := clientManager.GetWhatsmeowClient(txtid)
		if client == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}

		groupJID := r.URL.Query().Get("groupJID")
		if groupJID == "" {
			s.Respond(w, r, http.StatusBadRequest, errors.New("missing groupJID parameter"))
			return
		}

		group, ok := parseJID(groupJID)
		if !ok {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not parse Group JID"))
			return
		}

		resp, err := client.GetGroupRequestParticipants(r.Context(), group)
		if err != nil {
			msg := fmt.Sprintf("Failed to get group request participants: %v", err)
			log.Error().Msg(msg)
			s.Respond(w, r, http.StatusInternalServerError, errors.New(msg))
			return
		}

		responseJson, err := json.Marshal(resp)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
		} else {
			s.Respond(w, r, http.StatusOK, string(responseJson))
		}
	}
}

// UpdateGroupRequestParticipants approves or rejects pending requests to join
// the group. Action must be "approve" or "reject".
func (s *server) UpdateGroupRequestParticipants() http.HandlerFunc {

	type updateGroupRequestParticipantsStruct struct {
		GroupJID string
		Phone    []string
		Action   string
	}

	return func(w http.ResponseWriter, r *http.Request) {

		txtid := r.Context().Value("userinfo").(Values).Get("Id")

		client := clientManager.GetWhatsmeowClient(txtid)
		if client == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}

		decoder := json.NewDecoder(r.Body)
		var t updateGroupRequestParticipantsStruct
		err := decoder.Decode(&t)
		if err != nil {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not decode Payload"))
			return
		}

		group, ok := parseJID(t.GroupJID)
		if !ok {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not parse Group JID"))
			return
		}

		if len(t.Phone) < 1 {
			s.Respond(w, r, http.StatusBadRequest, errors.New("missing Phone in Payload"))
			return
		}

		phoneParsed := make([]types.JID, len(t.Phone))
		for i, phone := range t.Phone {
			phoneParsed[i], ok = parseJID(phone)
			if !ok {
				s.Respond(w, r, http.StatusBadRequest, errors.New("could not parse Phone"))
				return
			}
		}

		if t.Action == "" {
			s.Respond(w, r, http.StatusBadRequest, errors.New("missing Action in Payload"))
			return
		}

		var action whatsmeow.ParticipantRequestChange
		switch t.Action {
		case "approve":
			action = whatsmeow.ParticipantChangeApprove
		case "reject":
			action = whatsmeow.ParticipantChangeReject
		default:
			s.Respond(w, r, http.StatusBadRequest, errors.New("invalid Action in Payload (must be approve or reject)"))
			return
		}

		_, err = client.UpdateGroupRequestParticipants(r.Context(), group, phoneParsed, action)
		if err != nil {
			log.Error().Str("error", fmt.Sprintf("%v", err)).Msg("failed to update group request participants")
			msg := fmt.Sprintf("failed to update group request participants: %v", err)
			s.Respond(w, r, http.StatusInternalServerError, errors.New(msg))
			return
		}

		response := map[string]interface{}{"Details": "Group request participants updated successfully"}
		responseJson, err := json.Marshal(response)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
		} else {
			s.Respond(w, r, http.StatusOK, string(responseJson))
		}
	}
}

// SetGroupJoinApprovalMode toggles whether new members must be approved by an
// admin before joining the group.
func (s *server) SetGroupJoinApprovalMode() http.HandlerFunc {

	type setGroupJoinApprovalModeStruct struct {
		GroupJID string `json:"groupjid"`
		Mode     bool   `json:"mode"`
	}

	return func(w http.ResponseWriter, r *http.Request) {

		txtid := r.Context().Value("userinfo").(Values).Get("Id")

		client := clientManager.GetWhatsmeowClient(txtid)
		if client == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}

		decoder := json.NewDecoder(r.Body)
		var t setGroupJoinApprovalModeStruct
		err := decoder.Decode(&t)
		if err != nil {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not decode Payload"))
			return
		}

		group, ok := parseJID(t.GroupJID)
		if !ok {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not parse Group JID"))
			return
		}

		err = client.SetGroupJoinApprovalMode(r.Context(), group, t.Mode)
		if err != nil {
			log.Error().Str("error", fmt.Sprintf("%v", err)).Msg("failed to set group join approval mode")
			msg := fmt.Sprintf("failed to set group join approval mode: %v", err)
			s.Respond(w, r, http.StatusInternalServerError, errors.New(msg))
			return
		}

		response := map[string]interface{}{"Details": "Group join approval mode updated successfully"}
		responseJson, err := json.Marshal(response)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
		} else {
			s.Respond(w, r, http.StatusOK, string(responseJson))
		}
	}
}

// SetGroupMemberAddMode configures who is allowed to add participants to the
// group: only admins (admin_add) or any member (all_member_add).
func (s *server) SetGroupMemberAddMode() http.HandlerFunc {

	type setGroupMemberAddModeStruct struct {
		GroupJID string `json:"groupjid"`
		Mode     string `json:"mode"`
	}

	return func(w http.ResponseWriter, r *http.Request) {

		txtid := r.Context().Value("userinfo").(Values).Get("Id")

		client := clientManager.GetWhatsmeowClient(txtid)
		if client == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}

		decoder := json.NewDecoder(r.Body)
		var t setGroupMemberAddModeStruct
		err := decoder.Decode(&t)
		if err != nil {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not decode Payload"))
			return
		}

		group, ok := parseJID(t.GroupJID)
		if !ok {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not parse Group JID"))
			return
		}

		mode, ok := parseGroupMemberAddMode(t.Mode, false)
		if !ok {
			s.Respond(w, r, http.StatusBadRequest, errors.New("invalid Mode in Payload, must be admin_add or all_member_add"))
			return
		}

		err = client.SetGroupMemberAddMode(r.Context(), group, mode)
		if err != nil {
			log.Error().Str("error", fmt.Sprintf("%v", err)).Msg("failed to set group member add mode")
			msg := fmt.Sprintf("failed to set group member add mode: %v", err)
			s.Respond(w, r, http.StatusInternalServerError, errors.New(msg))
			return
		}

		response := map[string]interface{}{"Details": "Group member add mode updated successfully"}
		responseJson, err := json.Marshal(response)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
		} else {
			s.Respond(w, r, http.StatusOK, string(responseJson))
		}
	}
}
