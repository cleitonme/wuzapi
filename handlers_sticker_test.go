package main

import (
	"context"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestBuildAudioStickerMessageWrapsAudioSticker(t *testing.T) {
	sticker := &waE2E.StickerMessage{
		URL:        proto.String("https://mmg.whatsapp.net/image.enc"),
		Mimetype:   proto.String("image/webp"),
		IsAnimated: proto.Bool(true),
		Audio: &waE2E.StickerMessage_AudioMessage{AudioMessage: &waE2E.AudioMessage{
			URL:      proto.String("https://mmg.whatsapp.net/audio.enc"),
			Mimetype: proto.String(audioStickerMime),
			Seconds:  proto.Uint32(6),
		}},
	}

	msg := buildAudioStickerMessage(sticker)
	if msg.GetStickerMessage() != nil {
		t.Fatal("outer message must not carry stickerMessage directly")
	}

	inner := msg.GetAudioStickerMessage().GetMessage()
	if inner == nil || inner.GetStickerMessage() == nil {
		t.Fatal("audioStickerMessage must contain a stickerMessage")
	}
	if got := inner.GetStickerMessage().GetURL(); got != "https://mmg.whatsapp.net/image.enc" {
		t.Errorf("sticker URL = %q, want image URL", got)
	}
	if !inner.GetStickerMessage().GetIsAnimated() {
		t.Error("audio sticker must be marked as animated")
	}
	audio := inner.GetStickerMessage().GetAudioMessage()
	if got := audio.GetMimetype(); got != audioStickerMime {
		t.Errorf("audio mimetype = %q, want %q", got, audioStickerMime)
	}
	if got := audio.GetSeconds(); got != 6 {
		t.Errorf("audio seconds = %d, want 6", got)
	}

	raw, err := protojson.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	for _, want := range []string{`"audioStickerMessage"`, `"stickerMessage"`, `"audioMessage"`, `"audio/ogg; codecs=opus"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("marshalled message does not contain %s: %s", want, raw)
		}
	}
}

func TestResolveAudioStickerDataRejectsNonAudio(t *testing.T) {
	_, _, err := resolveAudioStickerData(context.Background(), "data:image/webp;base64,UklGRg==", "")
	if err == nil || !strings.Contains(err.Error(), "must be an audio file") {
		t.Fatalf("error = %v, want audio file type error", err)
	}

	_, _, err = resolveAudioStickerData(context.Background(), "not-a-data-uri", "")
	if err == nil || !strings.Contains(err.Error(), "should start with") {
		t.Fatalf("error = %v, want data URI/URL error", err)
	}
}

func TestResolveAudioStickerDataKeepsOggOpus(t *testing.T) {
	data, mime, err := resolveAudioStickerData(context.Background(), "data:audio/ogg;base64,T2dnUw==", "audio/ogg; codecs=opus")
	if err != nil {
		t.Fatalf("resolve audio sticker data: %v", err)
	}
	if mime != audioStickerMime {
		t.Errorf("mime = %q, want %q", mime, audioStickerMime)
	}
	if string(data) != "OggS" {
		t.Errorf("data = %q, want OggS", data)
	}
}
