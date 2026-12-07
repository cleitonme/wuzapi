package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
)

// errNotGroupAdmin is returned when the authenticated account tries to revoke
// another participant's message but is not an admin of the target group.
var errNotGroupAdmin = errors.New("authenticated user is not a group admin")

var revokeSenderPattern = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(?::([0-9]+))?@(s\.whatsapp\.net|lid|c\.us)$`)

// parseRevokeSender validates the original message author before it is used in
// a revoke. types.ParseJID alone also accepts server-only strings and silently
// truncates device numbers, so validate the complete user JID first.
func parseRevokeSender(value string) (types.JID, error) {
	if value == "" {
		return types.EmptyJID, nil
	}
	invalid := fmt.Errorf("invalid SenderJID: expected a complete numeric user JID ending in @s.whatsapp.net or @lid")
	parts := revokeSenderPattern.FindStringSubmatch(value)
	if parts == nil {
		return types.EmptyJID, invalid
	}
	for i, bits := range []int{8, 16} {
		if parts[i+2] != "" {
			if _, err := strconv.ParseUint(parts[i+2], 10, bits); err != nil {
				return types.EmptyJID, invalid
			}
		}
	}
	sender, err := types.ParseJID(value)
	if err != nil {
		return types.EmptyJID, invalid
	}
	if sender.Server == types.LegacyUserServer {
		sender.Server = types.DefaultUserServer
	}
	return sender.ToNonAD(), nil
}

// buildDeleteMessage builds the revoke message. When SenderJID is empty (or
// matches the account's own identity) Whatsmeow marks the key as FromMe and it
// revokes the authenticated user's own message. To revoke another participant's
// message the sender JID is required, and that is only valid inside group chats.
func buildDeleteMessage(client *whatsmeow.Client, chat types.JID, senderValue, id string) (*waE2E.Message, error) {
	sender, err := parseRevokeSender(senderValue)
	if err != nil {
		return nil, err
	}
	message := client.BuildRevoke(chat, sender, id)
	// Let Whatsmeow recognize either of the account's own PN/LID identities.
	// Providing one's own SenderJID must not require a group or admin privileges.
	if !message.GetProtocolMessage().GetKey().GetFromMe() && chat.Server != types.GroupServer {
		return nil, fmt.Errorf("SenderJID for another user is only supported in group chats")
	}
	return message, nil
}

// getGroupInfoForRevoke is a test seam over Client.GetGroupInfo. It is fetched
// fresh (not from cache) so a revoked admin permission cannot be reused.
var getGroupInfoForRevoke = func(ctx context.Context, client *whatsmeow.Client, jid types.JID) (*types.GroupInfo, error) {
	return client.GetGroupInfo(ctx, jid)
}

func ownRevokeJIDs(client *whatsmeow.Client) []types.JID {
	if client == nil || client.Store == nil {
		return nil
	}
	var jids []types.JID
	if client.Store.ID != nil {
		jids = append(jids, client.Store.ID.ToNonAD())
	}
	if !client.Store.LID.IsEmpty() {
		jids = append(jids, client.Store.LID.ToNonAD())
	}
	return jids
}

func sameUserJID(a, b types.JID) bool {
	if a.IsEmpty() || b.IsEmpty() {
		return false
	}
	return a.ToNonAD() == b.ToNonAD()
}

// userIsGroupAdmin reports whether any of the given own identities is an admin
// or super admin of the group described by info.
func userIsGroupAdmin(info *types.GroupInfo, ownJIDs ...types.JID) bool {
	if info == nil {
		return false
	}
	for _, participant := range info.Participants {
		if !participant.IsAdmin && !participant.IsSuperAdmin {
			continue
		}
		for _, own := range ownJIDs {
			if sameUserJID(participant.JID, own) ||
				sameUserJID(participant.PhoneNumber, own) ||
				sameUserJID(participant.LID, own) {
				return true
			}
		}
	}
	return false
}
