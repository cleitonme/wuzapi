package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestWrapGroupStatusMessage(t *testing.T) {
	tests := []struct {
		name  string
		inner *waE2E.Message
		check func(*testing.T, *waE2E.Message)
	}{
		{
			name:  "text",
			inner: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("Aviso para o grupo")}},
			check: func(t *testing.T, m *waE2E.Message) {
				if !m.GetExtendedTextMessage().GetContextInfo().GetIsGroupStatus() {
					t.Fatal("extendedTextMessage.contextInfo.isGroupStatus not set")
				}
			},
		},
		{
			name:  "image",
			inner: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("Aviso")}},
			check: func(t *testing.T, m *waE2E.Message) {
				if !m.GetImageMessage().GetContextInfo().GetIsGroupStatus() {
					t.Fatal("imageMessage.contextInfo.isGroupStatus not set")
				}
			},
		},
		{
			name:  "video",
			inner: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: proto.String("Aviso")}},
			check: func(t *testing.T, m *waE2E.Message) {
				if !m.GetVideoMessage().GetContextInfo().GetIsGroupStatus() {
					t.Fatal("videoMessage.contextInfo.isGroupStatus not set")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wrapped := wrapGroupStatusMessage(tt.inner)
			if wrapped.GetGroupStatusMessageV2().GetMessage() == nil {
				t.Fatal("missing groupStatusMessageV2 wrapper")
			}
			if wrapped.GetGroupStatusMessageV2().GetMessage() != tt.inner {
				t.Fatal("wrapper does not reference the original content")
			}
			tt.check(t, tt.inner)
		})
	}
}

func TestWrapGroupStatusMessagePreservesContextInfo(t *testing.T) {
	inner := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"5511999999999@s.whatsapp.net"}},
	}}
	wrapGroupStatusMessage(inner)

	ci := inner.GetImageMessage().GetContextInfo()
	if !ci.GetIsGroupStatus() {
		t.Fatal("isGroupStatus not set")
	}
	if len(ci.GetMentionedJID()) != 1 {
		t.Fatal("existing contextInfo fields were lost")
	}
}

// TestUnwrapGroupStatusMessage guards the whatsmeow fork patch: events.UnwrapRaw
// must unwrap groupStatusMessageV2 so stanza type/media detection sees the inner
// content and the IsGroupStatus flag is exposed.
func TestUnwrapGroupStatusMessage(t *testing.T) {
	inner := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}
	wrapped := wrapGroupStatusMessage(inner)

	unwrapped := (&events.Message{RawMessage: wrapped}).UnwrapRaw()
	if !unwrapped.IsGroupStatus {
		t.Fatal("UnwrapRaw did not set IsGroupStatus")
	}
	if unwrapped.Message.GetImageMessage() == nil {
		t.Fatal("UnwrapRaw did not unwrap groupStatusMessageV2 content")
	}
}
