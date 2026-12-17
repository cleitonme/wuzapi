package main

import (
	"encoding/json"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestBuildCopySignupParamsJSON(t *testing.T) {
	raw, err := buildCopySignupParamsJSON(" PROMO10 ", 1700000000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var params map[string]any
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if params["signup_id"] != "promo_promo10" {
		t.Fatalf("signup_id = %v", params["signup_id"])
	}
	if params["subscription_timestamp"] != float64(1700000000) {
		t.Fatalf("subscription_timestamp = %v", params["subscription_timestamp"])
	}
	if params["promo_code"] != "PROMO10" {
		t.Fatalf("promo_code = %v", params["promo_code"])
	}
	if _, ok := params["display_text"]; ok {
		t.Fatalf("inapp_signup params must not include display_text")
	}

	if _, err := buildCopySignupParamsJSON("   ", 1700000000); err == nil {
		t.Fatalf("expected error for empty copy code")
	}
}

func TestBuildButtonsBizNode(t *testing.T) {
	cases := []struct {
		flow  string
		wantV string
		hasV  bool
	}{
		{flow: buttonFlowInAppSignup, hasV: false},
		{flow: buttonFlowPaymentInfo, hasV: false},
		{flow: buttonFlowMixed, wantV: "9", hasV: true},
	}

	for _, tc := range cases {
		nodes := buildButtonsBizNode(tc.flow)
		if len(nodes) != 1 || nodes[0].Tag != "biz" {
			t.Fatalf("%s: invalid biz node: %#v", tc.flow, nodes)
		}
		interactiveNodes, ok := nodes[0].Content.([]waBinary.Node)
		if !ok || len(interactiveNodes) != 1 {
			t.Fatalf("%s: invalid biz content: %#v", tc.flow, nodes[0].Content)
		}
		interactive := interactiveNodes[0]
		if interactive.Attrs["type"] != "native_flow" || interactive.Attrs["v"] != "1" {
			t.Fatalf("%s: invalid interactive attrs: %#v", tc.flow, interactive.Attrs)
		}
		nativeFlowNodes, ok := interactive.Content.([]waBinary.Node)
		if !ok || len(nativeFlowNodes) != 1 {
			t.Fatalf("%s: invalid interactive content: %#v", tc.flow, interactive.Content)
		}
		nativeFlow := nativeFlowNodes[0]
		if nativeFlow.Attrs["name"] != tc.flow {
			t.Fatalf("%s: native_flow name = %v", tc.flow, nativeFlow.Attrs["name"])
		}
		v, ok := nativeFlow.Attrs["v"]
		if ok != tc.hasV || (tc.hasV && v != tc.wantV) {
			t.Fatalf("%s: native_flow v = %v (present=%v)", tc.flow, v, ok)
		}
	}
}

func TestBuildButtonsNativeFlowMessage(t *testing.T) {
	btns := []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
		Name:             proto.String(buttonFlowInAppSignup),
		ButtonParamsJSON: proto.String(`{"promo_code":"PROMO10"}`),
	}}
	msg := buildButtonsNativeFlowMessage(btns, `{"promo_code":"PROMO10"}`)
	if msg.GetMessageVersion() != 1 {
		t.Fatalf("message version = %d", msg.GetMessageVersion())
	}
	if msg.GetMessageParamsJSON() != `{"promo_code":"PROMO10"}` {
		t.Fatalf("messageParamsJson = %q", msg.GetMessageParamsJSON())
	}

	noParams := buildButtonsNativeFlowMessage(btns, "")
	if noParams.MessageParamsJSON != nil {
		t.Fatalf("messageParamsJson should be omitted when empty")
	}
}
